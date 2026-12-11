package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Maks9m/TinyCask/internal/compactor"
)

// Compact merges every sealed data file into one compact_<Lo>_<Hi>_<M>.data
// that holds only the live records, then deletes the inputs (DD 2.5,
// ARCHITECTURE §5.5). It blocks until the merge ends. Put, Delete and Get
// keep working during it; a write made during the merge wins over the copy.
//
// Under the writer lock it reserves the output's ID M and rolls the active
// segment to the next ID, so M is above every input and below the new
// active segment; the merge itself runs without the lock. Only one
// compaction runs at a time.
//
// Close, or canceling ctx, stops a merge promptly: before its output is
// committed the .tmp is removed and nothing else changes (DD 2.5.7).
//
// Errors: ErrClosed (also when Close stopped the merge);
// ErrCompactionRunning; ErrReadOnly if the store refuses writes or a failed
// fsync during the merge left it so (DD 2.7.3); ErrNoSpace if the device
// filled up (the merge was undone, the engine stays writable); ErrIO
// wrapping any other failure, such as an I/O error (DD 2.3.3.4). A
// canceled ctx returns ctx's error, wrapped: it is the caller's own
// decision, not a failure of the engine.
func (e *Engine) Compact(ctx context.Context) error {
	_, err := e.runCompaction(ctx, e.planFullMergeLocked)
	return err
}

// CompactStep runs one step of incremental compaction (DD 2.5, ARCHITECTURE
// §5.5): it merges the window DD 2.5.8 selects, a run of adjacent sealed
// files of bounded total size, into one output that takes the window's
// place in replay order. It does not roll the active segment. It reports
// whether a step ran: false, nil means no window is admissible and nothing
// changed. Put, Delete and Get keep working during it, and a write made
// during it wins over the copy (DD 2.5.5).
//
// Errors are Compact's: one compaction of either kind runs at a time
// (ErrCompactionRunning), and Close or ctx stop it the same way.
func (e *Engine) CompactStep(ctx context.Context) (bool, error) {
	return e.runCompaction(ctx, e.planStepLocked)
}

// planFunc is step 1 of ARCHITECTURE §5.5 for one mode, run under the
// writer lock: it picks the window, reserves the output's ID and returns
// the job (windowJobLocked), or ok = false if there is nothing to merge.
type planFunc func() (job compactor.Job, ok bool, err error)

// runCompaction runs one compaction of either mode (DD 2.5): single-flight
// across both, plan under the writer lock, the merge without it, and the
// counter transfer at the end. It reports whether a merge ran; a plan with
// nothing to merge changes nothing and returns false, nil. Errors are
// Compact's.
func (e *Engine) runCompaction(ctx context.Context, plan planFunc) (bool, error) {
	if e.closed.Load() {
		return false, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("engine: compact: %w", err)
	}
	if !e.compacting.CompareAndSwap(false, true) {
		return false, ErrCompactionRunning
	}
	defer e.compacting.Store(false)

	// The merge stops when the caller's ctx ends or Close cancels it.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	job, ok, err := e.beginCompaction(cancel, plan)
	if err != nil || !ok {
		return false, err
	}
	res, err := compactor.Run(ctx, job)
	e.endCompaction(job, res)
	if err != nil {
		return true, e.compactError(err)
	}
	e.completedCompactions.Add(1)
	if res.HintErr != nil {
		// The merge is complete; the next Open scans this output instead
		// (DD 2.5.4).
		e.opts.Logger.Warn("engine: compaction finished without a hint file",
			"output", job.OutputName(), "err", res.HintErr)
	}
	e.opts.Logger.Info("engine: compaction finished",
		"output", job.OutputName(), "inputs", len(job.Inputs), "copied", res.Copied,
		"tombstones", res.Tombstones, "swapped", res.Swapped,
		"input_bytes", res.InputBytes, "output_bytes", res.OutputBytes, "hint", res.HintErr == nil)
	return true, nil
}

// beginCompaction runs plan under the writer lock and, if it found a
// window, registers the merge with Close, and stop as the way Close cancels
// it, before releasing the lock (ARCHITECTURE §5.7 step 1).
func (e *Engine) beginCompaction(stop context.CancelFunc, plan planFunc) (compactor.Job, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.writableLocked(); err != nil {
		return compactor.Job{}, false, err
	}
	job, ok, err := plan()
	if err != nil || !ok {
		return compactor.Job{}, false, err
	}
	// Under e.mu with closed false, so this Add happens before Close's Wait.
	e.compactions.Add(1)
	e.stopCompaction = stop
	return job, true, nil
}

// planFullMergeLocked is step 1 of a full merge (ARCHITECTURE §5.5):
// reserve the output's ID M, then roll the active segment to the next ID,
// so M is above every input (DD 2.5.1); the window is every sealed file,
// which has clean predecessors. With no ID left the store refuses writes
// (DD 2.1, Storage item 7). e.mu must be held.
func (e *Engine) planFullMergeLocked() (compactor.Job, bool, error) {
	output, err := e.reserveIDLocked()
	if err != nil {
		return compactor.Job{}, false, e.translateWrite(fmt.Errorf("engine: compact: %w", err))
	}
	if err = e.rollLocked(); err != nil {
		return compactor.Job{}, false, e.translateWrite(fmt.Errorf("engine: compact: roll: %w", err))
	}
	// The roll sealed at least the old active segment, so there is an input.
	window := e.store.SealedFiles()
	if len(window) == 0 {
		return compactor.Job{}, false, translate(errors.New("engine: compact: no sealed file after the roll"))
	}
	return e.windowJobLocked(window, true, output), true, nil
}

// endCompaction unregisters the merge, applies its counter transfer and
// resets diskBytes from the file set, which the merge added to and dropped
// from. Under the writer lock, so no append lands between the read and the
// store. liveBytes needs no update: a swap points a key at a copy of the
// same size (ARCHITECTURE §4). Done comes last, after mu is released: Close
// waits for it.
func (e *Engine) endCompaction(job compactor.Job, res compactor.Result) {
	defer e.compactions.Done()
	e.mu.Lock()
	defer e.mu.Unlock()
	e.stopCompaction = nil
	e.transferCountersLocked(job, res)
	e.diskBytes.Store(e.store.DiskBytes())
}

// transferCountersLocked is the counter half of ARCHITECTURE §5.5 step 7
// (DD 2.5.5): the output gets its Size, the size of the tombstones it kept
// as Tomb, and the Live bytes of the swaps that applied, which leave their
// input files; the counters of inputs no longer in the file set are
// deleted. It reads what the merge actually did, so a merge that failed
// midway leaves the counters equal to the files that are still served. A commit between the swap and now may already have taken
// bytes from the output's Live; the sum is right once the swapped bytes
// arrive (ARCHITECTURE §6). e.mu must be held.
func (e *Engine) transferCountersLocked(job compactor.Job, res compactor.Result) {
	served := make(map[uint32]bool)
	for _, id := range e.store.SealedIDs() {
		served[id] = true
	}
	if served[job.Output] {
		out := e.files.of(job.Output)
		out.Size = res.OutputBytes
		out.Tomb = res.TombBytes
		for from, n := range res.SwappedFrom {
			out.Live += n
			e.files.of(from).Live -= n
		}
	}
	for _, id := range job.Inputs {
		if !served[id] {
			delete(e.files, id)
		}
	}
}

// compactLoop is the automatic trigger (DD 2.5, "Умова запуску";
// ARCHITECTURE §5.5): on every tick it checks the thresholds and, if they
// are met, runs a merge to completion before reading the next tick, so its
// own merges never overlap. Close cancels ctx, which also stops a running
// merge, and waits for the loop (ARCHITECTURE §6).
func (e *Engine) compactLoop(ctx context.Context, ticks <-chan time.Time, stop func()) {
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			e.compactCheck(ctx)
			e.opts.hooks.afterCompactCheck()
		}
	}
}

// compactCheck runs steps one after another while 1 - liveBytes/diskBytes
// ≥ CompactRatio and diskBytes ≥ CompactMinBytes, until no window is
// admissible, ctx ends or a step fails (DD 2.5, "Умова запуску"). Steps
// end, since each one shrinks the data files by at least r·ΣSize > 0
// (DD 2.5.8). A failed step is logged here, since there is no caller, and
// tried again at a later check. It leaves the engine read-only only if a
// sync failed (DD 2.5.7), and a read-only engine is not checked again.
func (e *Engine) compactCheck(ctx context.Context) {
	for e.compactDue() {
		ran, err := e.CompactStep(ctx)
		switch {
		case err == nil && ran:
			continue // the condition may still hold
		case err == nil, ctx.Err() != nil:
			// No admissible window, or Close is stopping the trigger.
		case errors.Is(err, ErrCompactionRunning):
			// A Compact call is merging already; that serves the same purpose.
		default:
			e.opts.Logger.Error("engine: automatic compaction failed, will retry at a later check",
				"dir", e.dir, "read_only", !e.store.Writable(), "err", err)
		}
		return
	}
}

// compactDue reports whether the trigger's thresholds hold on a writable,
// open engine.
func (e *Engine) compactDue() bool {
	if e.closed.Load() || !e.store.Writable() {
		return false
	}
	live, disk := e.liveBytes.Load(), e.diskBytes.Load()
	return disk >= e.opts.CompactMinBytes && garbageRatio(live, disk) >= e.opts.CompactRatio
}

// compactError translates a failed merge. A merge stopped by Close is
// ErrClosed; one stopped by the caller's ctx keeps ctx's error; anything
// else goes through the two-stage translation (ARCHITECTURE §8).
func (e *Engine) compactError(err error) error {
	canceled := errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
	switch {
	case !e.store.Writable():
		return e.translateWrite(err)
	case canceled && e.closed.Load():
		return fmt.Errorf("%w: compaction stopped: %w", ErrClosed, err)
	case canceled:
		return fmt.Errorf("engine: compact: %w", err)
	}
	return e.translateWrite(err)
}
