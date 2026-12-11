package compactor

import (
	"context"
	"errors"
	"fmt"

	"github.com/Maks9m/TinyCask/internal/index"
	"github.com/Maks9m/TinyCask/internal/storage"
)

// Index is the part of the KeyDir a merge uses: the liveness lookup and the
// batched conditional swap (ARCHITECTURE §4). *index.KeyDir implements it;
// tests wrap it to watch the batches.
type Index interface {
	Get(key []byte) (index.Entry, bool)
	UpdateIfBatch(items []index.Swap, onSwap func(index.Swap)) (int, error)
}

// Job is one merge of a window, prepared by the engine under its writer
// lock (ARCHITECTURE §5.5 step 1): the output ID is reserved and every
// input is sealed and below it.
type Job struct {
	Store *storage.Store
	Index Index
	// Output is M, the reserved ID of compact_<Lo>_<Hi>_<M>.data.
	Output uint32
	// Interval is [Lo, Hi], the union of the inputs' intervals: the place
	// the output takes in replay order (DD 2.1, Storage item 8).
	Interval storage.Interval
	// Inputs is the window: sealed files adjacent in replay order, listed
	// in that order, every one below Output (DD 2.5.1). IDs need not
	// ascend: an earlier output may have a higher ID than a later segment.
	Inputs []uint32
	// CleanPredecessors is true if no file before the window in replay
	// order holds a stale PUT (DD 2.5). Then every older PUT of a deleted
	// key is in the window and the window's tombstones can be dropped;
	// otherwise a tombstone of a key absent from KeyDir is kept (DD 2.5.2).
	// A full merge always has it.
	CleanPredecessors bool
	// SyncActive makes the merge fsync the active segment before its commit
	// (DD 2.5.3). A PUT or tombstone is dropped when KeyDir points at a newer
	// record, which may lie unsynced in the active segment; without the
	// fsync a power loss could lose the newer record after the commit made
	// the old one unreachable (DD 2.7.1). Not needed under SyncAlways, where
	// KeyDir points only at synced records.
	SyncActive bool
	// ScanChunkSize is the scanner's read size; <= 0 means the default.
	ScanChunkSize int

	// Hooks are the merge's test hooks; the zero value runs none.
	Hooks Hooks
}

// Hooks are a merge's test hooks (ARCHITECTURE §6); nil means none. They
// are exported only because the engine's tests set them through
// engine.Options; the engine's own API has no hooks.
type Hooks struct {
	// AfterCopy runs once every live record is in the .tmp, before Sync.
	AfterCopy func()
	// AfterSwap runs after the KeyDir swap, before the inputs are dropped.
	AfterSwap func()
}

// Result says how far a merge got and what it moved.
type Result struct {
	// Copied is the number of live PUT records written to the output.
	Copied int
	// Tombstones is the number of tombstones kept in the output, and
	// TombBytes their size: the output's Tomb counter (DD 2.5.2).
	Tombstones int
	TombBytes  int64
	// Swapped is the number of KeyDir entries moved to the output. Keys
	// rewritten or deleted during the merge are not (DD 2.5.5).
	Swapped int
	// SwappedFrom is, per input file ID, the size of the records whose
	// KeyDir entries the swap moved to the output: the Live bytes the
	// engine moves from that file to the output (DD 2.5.5, ARCHITECTURE §5.5
	// step 7). Only swaps that applied count.
	SwappedFrom map[uint32]int64
	// Committed is true once compact_<Lo>_<Hi>_<M>.data exists and is durable: from
	// then on it supersedes every input on disk (DD 2.4.2).
	Committed bool
	// HintErr is why the merge finished without compact_<Lo>_<Hi>_<M>.hint, or nil
	// if the hint was written. Only a failure that left the Store writable
	// lands here; a failed fsync fails the merge instead (DD 2.5.4).
	HintErr error
	// InputBytes and OutputBytes are the sizes read and written.
	InputBytes, OutputBytes int64
}

// Run merges job's window into compact_<Lo>_<Hi>_<M>.data (ARCHITECTURE
// §5.5 steps 2–7). It holds no engine lock: Put, Delete and Get run
// alongside it.
//
//  2. copy every live PUT, and every tombstone the window must keep, to
//     the .tmp, adding hint entries (copyWindow; DD 2.5.2);
//  3. fsync the active segment if job.SyncActive, so every newer record
//     the copy relied on is durable; then Sync the output, Rename it to
//     .data, SyncDir; an empty output is committed too,
//     since its name records that it supersedes the window;
//  4. write the .hint the same way (DD 2.5.4);
//  5. register the output as sealed file M;
//  6. swap KeyDir in batches of at most index.MaxBatch, only where the
//     entry is still exactly the copied record, so writes made during the
//     merge win (DD 2.5.5);
//  7. drop the inputs and their hints, and sync the directory.
//
// Failures (DD 2.5.7): before the commit, a canceled ctx or any error
// removes the .tmp and changes nothing else; a failed Sync or SyncDir also
// damages the Store. After the commit a failed Register or swap damages the
// Store too, since the output is not served but supersedes the window on
// disk; a failed remove of an input does not (recovery removes leftovers).
// After the commit ctx is ignored, since the remaining
// steps are short and the output already supersedes the inputs on disk.
// The hint is optional: a failure that leaves the Store writable is kept
// in Result.HintErr and the merge goes on without a hint.
func Run(ctx context.Context, job Job) (Result, error) {
	if err := job.check(); err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, fmt.Errorf("compactor: %w", err)
	}
	out, err := job.Store.CreateCompactOutput(job.OutputName())
	if err != nil {
		return Result{}, fmt.Errorf("compactor: %w", err)
	}
	hint := &storage.HintWriter{}
	res, pending, err := copyWindow(ctx, job, out, hint)
	if err == nil {
		runHook(job.Hooks.AfterCopy)
		if err = ctx.Err(); err != nil {
			err = fmt.Errorf("compactor: %w", err)
		}
	}
	if err == nil && job.SyncActive {
		// A failure damages the Store (DD 2.7.3); the merge is undone.
		if err = job.Store.SyncActive(); err != nil {
			err = fmt.Errorf("compactor: sync active segment: %w", err)
		}
	}
	if err == nil {
		err = out.Commit()
	}
	if err != nil {
		return res, errors.Join(err, out.Abort())
	}
	res.Committed = true

	if err = out.WriteHint(hint); err != nil {
		if !job.Store.Writable() {
			return res, fmt.Errorf("compactor: hint: %w", err)
		}
		res.HintErr = err
	}
	// From here on the output supersedes the window on disk. If it cannot
	// be served, or KeyDir not moved to it, memory and disk disagree, and a
	// later merge could write an output the next recovery rejects; so the
	// Store refuses writes until a reopen (DD 2.5.7).
	if err = job.Store.Register(out.Name()); err != nil {
		return res, job.Store.Damage(fmt.Errorf("compactor: register %s: %w", out.Name(), err))
	}
	if res.Swapped, res.SwappedFrom, err = swap(job, pending); err != nil {
		return res, job.Store.Damage(err)
	}
	runHook(job.Hooks.AfterSwap)
	if err = job.Store.Drop(job.Inputs); err != nil {
		return res, fmt.Errorf("compactor: drop inputs: %w", err)
	}
	return res, nil
}

// OutputName is the file the merge commits, compact_<Lo>_<Hi>_<M>.data.
func (job Job) OutputName() storage.FileName {
	return storage.CompactFile(job.Interval, job.Output)
}

// check rejects a job that would break the merge rules (DD 2.5.1). The
// engine builds jobs correctly, so a failure here is a bug.
func (job Job) check() error {
	if job.Store == nil || job.Index == nil {
		return errors.New("compactor: job has no store or index")
	}
	if iv := job.Interval; iv.Lo > iv.Hi || iv.Hi >= job.Output {
		return fmt.Errorf("compactor: interval %v of output %d breaks lo <= hi < id (DD 2.1)", iv, job.Output)
	}
	if len(job.Inputs) == 0 {
		return errors.New("compactor: empty window")
	}
	seen := make(map[uint32]bool, len(job.Inputs))
	for _, id := range job.Inputs {
		if id >= job.Output {
			return fmt.Errorf("compactor: input %d is not below output %d", id, job.Output)
		}
		if seen[id] {
			return fmt.Errorf("compactor: input %d is in the window twice", id)
		}
		seen[id] = true
	}
	return nil
}

// swap points every copied key at the output, at most index.MaxBatch keys
// per KeyDir lock (DD 2.5.5), and returns how many moved and their record
// sizes per input file. A key whose entry is no longer exactly the copied
// record was rewritten or deleted during the merge and keeps its state.
// The condition must be the exact match: a step does not roll, so the
// active segment's ID may be below the output's.
func swap(job Job, pending []index.Swap) (int, map[uint32]int64, error) {
	from := make(map[uint32]int64)
	// Runs under KeyDir's write lock: arithmetic only.
	onSwap := func(s index.Swap) {
		from[s.From.FileID] += storage.RecordSize(len(s.Key), s.From.ValueSize)
	}
	swapped := 0
	for start := 0; start < len(pending); start += index.MaxBatch {
		n, err := job.Index.UpdateIfBatch(pending[start:min(start+index.MaxBatch, len(pending))], onSwap)
		if err != nil {
			return swapped, from, fmt.Errorf("compactor: swap: %w", err)
		}
		swapped += n
	}
	return swapped, from, nil
}

func runHook(hook func()) {
	if hook != nil {
		hook()
	}
}
