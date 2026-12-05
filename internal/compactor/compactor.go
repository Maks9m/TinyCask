package compactor

import (
	"bytes"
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
	UpdateIfBatch(items []index.Swap, cond func(current index.Entry) bool) (int, error)
}

// Job is one merge, prepared by the engine under its writer lock
// (ARCHITECTURE §5.5 step 1): the output ID is reserved and every input is
// sealed and below it.
type Job struct {
	Store *storage.Store
	Index Index
	// Output is M, the reserved ID of compact_<Lo>_<Hi>_<M>.data.
	Output uint32
	// Interval is [Lo, Hi], the union of the inputs' intervals: the place
	// the output takes in replay order (DD 2.1, Storage item 8).
	Interval storage.Interval
	// Inputs are all sealed files, ascending, every one below Output
	// (DD 2.5.1). A merge never takes a subset: dropped tombstones would
	// resurrect keys from the files left out.
	Inputs []uint32
	// ScanChunkSize is the scanner's read size; <= 0 means the default.
	ScanChunkSize int

	// Test hooks (ARCHITECTURE §6), nil means none. Exported only because
	// the engine's tests set them through engine.Options; the engine's own
	// API has no hooks.

	// AfterCopy runs once every live record is in the .tmp, before Sync.
	AfterCopy func()
	// AfterSwap runs after the KeyDir swap, before the inputs are dropped.
	AfterSwap func()
}

// Result says how far a merge got and what it moved.
type Result struct {
	// Copied is the number of live records written to the output.
	Copied int
	// Swapped is the number of KeyDir entries moved to the output. Keys
	// rewritten or deleted during the merge are not (DD 2.5.5).
	Swapped int
	// Committed is true once compact_<M>.data exists and is durable: from
	// then on it supersedes every input on disk (DD 2.4.2).
	Committed bool
	// HintErr is why the merge finished without compact_<M>.hint, or nil
	// if the hint was written. Only a failure that left the Store writable
	// lands here; a failed fsync fails the merge instead (DD 2.5.4).
	HintErr error
	// InputBytes and OutputBytes are the sizes read and written.
	InputBytes, OutputBytes int64
}

// Run merges job's inputs into compact_<M>.data (ARCHITECTURE §5.5 steps
// 2–7). It holds no engine lock: Put, Delete and Get run alongside it.
//
//  2. copy every live PUT record to compact_<M>.tmp, adding its hint entry;
//  3. Sync, Rename to compact_<M>.data, SyncDir;
//  4. write compact_<M>.hint the same way (DD 2.5.4);
//  5. register the output as sealed file M;
//  6. swap KeyDir in batches of at most index.MaxBatch, condition
//     FileID < M, so writes made during the merge win;
//  7. drop the inputs and their hints, and sync the directory.
//
// Failures (DD 2.5.7): before the commit, a canceled ctx or any error
// removes the .tmp and changes nothing else; a failed Sync or SyncDir also
// damages the Store. After the commit ctx is ignored, since the remaining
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
	res, pending, err := copyLive(ctx, job, out, hint)
	if err == nil {
		runHook(job.AfterCopy)
		if err = ctx.Err(); err != nil {
			err = fmt.Errorf("compactor: %w", err)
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
	if err = job.Store.Register(out.Name()); err != nil {
		return res, fmt.Errorf("compactor: register %s: %w", out.Name(), err)
	}
	if res.Swapped, err = swap(job, pending); err != nil {
		return res, err
	}
	runHook(job.AfterSwap)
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
	for i, id := range job.Inputs {
		if id >= job.Output {
			return fmt.Errorf("compactor: input %d is not below output %d", id, job.Output)
		}
		if i > 0 && id <= job.Inputs[i-1] {
			return fmt.Errorf("compactor: inputs are not ascending at %d", id)
		}
	}
	return nil
}

// copyLive scans the inputs in ascending ID order and appends every live
// PUT record to out with one Write each. A record is live only if KeyDir
// points at exactly its (FileID, ValueOffset) (DD 2.5.2); tombstones and
// older versions are dropped. ctx is checked before every record. Every
// copy gets a hint entry, in file order (DD 2.2.2).
func copyLive(ctx context.Context, job Job, out *storage.CompactOutput, hint *storage.HintWriter) (Result, []index.Swap, error) {
	var (
		res     Result
		pending []index.Swap
	)
	for _, id := range job.Inputs {
		sc, size, err := job.Store.NewFileScanner(id, storage.ScanOptions{ChunkSize: job.ScanChunkSize})
		if err != nil {
			return res, nil, fmt.Errorf("compactor: scan file %d: %w", id, err)
		}
		res.InputBytes += size
		for sc.Next() {
			if err := ctx.Err(); err != nil {
				return res, nil, fmt.Errorf("compactor: %w", err)
			}
			rec := sc.Record()
			if rec.Type != storage.TypePut {
				continue
			}
			cur, live := job.Index.Get(rec.Key)
			if !live || cur.FileID != id || cur.ValueOffset != sc.ValueOffset() {
				continue
			}
			swapItem, err := copyRecord(job.Output, out, rec, cur)
			if err != nil {
				return res, nil, err
			}
			if err := hint.Add(hintEntry(swapItem)); err != nil {
				return res, nil, fmt.Errorf("compactor: hint: %w", err)
			}
			pending = append(pending, swapItem)
			res.Copied++
		}
		if err := sc.Err(); err != nil {
			return res, nil, fmt.Errorf("compactor: scan file %d: %w", id, err)
		}
	}
	res.OutputBytes = out.Size()
	return res, pending, nil
}

// copyRecord re-encodes rec (same bytes: the format is deterministic),
// appends it and returns the swap that points its key at the copy.
func copyRecord(output uint32, out *storage.CompactOutput, rec storage.Record, cur index.Entry) (index.Swap, error) {
	frame, err := storage.Encode(rec)
	if err != nil {
		return index.Swap{}, fmt.Errorf("compactor: encode: %w", err)
	}
	off, err := out.Append(frame)
	if err != nil {
		return index.Swap{}, fmt.Errorf("compactor: %w", err)
	}
	return index.Swap{
		// Clone: the record aliases the scanner's buffer.
		Key: bytes.Clone(rec.Key),
		Entry: index.Entry{
			FileID:      output,
			ValueSize:   cur.ValueSize,
			ValueOffset: storage.ValueOffset(off, len(rec.Key)),
			Timestamp:   rec.Timestamp,
		},
	}, nil
}

// hintEntry describes the copy a swap points at: the hint and the swap
// carry the same entry, so a KeyDir built from the hint equals the one the
// swap builds (DD 3.4, property 7).
func hintEntry(s index.Swap) storage.HintEntry {
	return storage.HintEntry{
		Key:         s.Key,
		Timestamp:   s.Entry.Timestamp,
		Type:        storage.TypePut,
		ValueSize:   s.Entry.ValueSize,
		ValueOffset: s.Entry.ValueOffset,
	}
}

// swap points every copied key at the output, at most index.MaxBatch keys
// per KeyDir lock (DD 2.5.5). A key whose entry is no longer below the
// output was rewritten or deleted during the merge and keeps its state.
func swap(job Job, pending []index.Swap) (int, error) {
	cond := func(cur index.Entry) bool { return cur.FileID < job.Output }
	swapped := 0
	for start := 0; start < len(pending); start += index.MaxBatch {
		n, err := job.Index.UpdateIfBatch(pending[start:min(start+index.MaxBatch, len(pending))], cond)
		if err != nil {
			return swapped, fmt.Errorf("compactor: swap: %w", err)
		}
		swapped += n
	}
	return swapped, nil
}

func runHook(hook func()) {
	if hook != nil {
		hook()
	}
}
