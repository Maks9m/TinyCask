package engine

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/Maks9m/TinyCask/internal/compactor"
)

// Compact merges every sealed data file into one compact_<M>.data that
// holds only the live records, then deletes the inputs (DD 2.5,
// ARCHITECTURE §5.5). It blocks until the merge ends. Put, Delete and Get
// keep working during it; a write made during the merge wins over the copy.
//
// Under the writer lock it rolls the active segment A, reserves M = A+1 and
// makes A+2 the active segment; the merge itself runs without the lock.
// Only one compaction runs at a time.
//
// Close, or canceling ctx, stops a merge promptly: before its output is
// committed the .tmp is removed and nothing else changes (DD 2.5.7).
//
// Errors: ErrClosed (also when Close stopped the merge);
// ErrCompactionRunning; ErrReadOnly if the store refuses writes or a failed
// fsync during the merge left it so (DD 2.7.3); ErrNoSpace if the device
// filled up (the merge was undone, the engine stays writable); ErrCorrupt
// wrapping any other failure, such as an I/O error (DD 2.3.3.4). A
// canceled ctx returns ctx's error, wrapped: it is the caller's own
// decision, not a failure of the engine.
func (e *Engine) Compact(ctx context.Context) error {
	if e.closed.Load() {
		return ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("engine: compact: %w", err)
	}
	if !e.compacting.CompareAndSwap(false, true) {
		return ErrCompactionRunning
	}
	defer e.compacting.Store(false)

	// The merge stops when the caller's ctx ends or Close cancels it.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	job, err := e.beginCompaction(cancel)
	if err != nil {
		return err
	}
	res, err := compactor.Run(ctx, job)
	e.endCompaction()
	if err != nil {
		return e.compactError(err)
	}
	e.opts.Logger.Info("engine: compaction finished",
		"output", job.Output, "inputs", len(job.Inputs), "copied", res.Copied, "swapped", res.Swapped,
		"input_bytes", res.InputBytes, "output_bytes", res.OutputBytes)
	return nil
}

// beginCompaction is step 1 of ARCHITECTURE §5.5, under the writer lock:
// roll the active segment A straight to A+2, reserving A+1 as the output, so
// the output's ID is above every input and below every segment written
// during or after the merge (DD 2.5.1). It registers the merge with Close,
// and stop as the way Close cancels it, before releasing the lock.
func (e *Engine) beginCompaction(stop context.CancelFunc) (compactor.Job, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.writableLocked(); err != nil {
		return compactor.Job{}, err
	}
	active, _, ok := e.store.Active()
	if !ok {
		return compactor.Job{}, translate(errors.New("engine: compact: no active segment"))
	}
	if active > math.MaxUint32-2 {
		// No room for both the output and a new active segment.
		return compactor.Job{}, translate(fmt.Errorf("engine: compact: no file IDs left above %d", active))
	}
	output := active + 1
	if err := e.store.Roll(output + 1); err != nil {
		return compactor.Job{}, e.translateWrite(fmt.Errorf("engine: compact: roll: %w", err))
	}
	// Under e.mu with closed false, so this Add happens before Close's Wait.
	e.compactions.Add(1)
	e.stopCompaction = stop
	return compactor.Job{
		Store:     e.store,
		Index:     e.keydir,
		Output:    output,
		Inputs:    e.store.SealedIDs(),
		AfterCopy: e.opts.afterCopy,
		AfterSwap: e.opts.afterSwap,
	}, nil
}

// endCompaction unregisters the merge and resets diskBytes from the file
// set, which the merge added to and dropped from. Under the writer lock, so
// no append lands between the read and the store. liveBytes needs no
// update: a swap points a key at a copy of the same size (ARCHITECTURE §4).
// Done comes last, after mu is released: Close waits for it.
func (e *Engine) endCompaction() {
	defer e.compactions.Done()
	e.mu.Lock()
	defer e.mu.Unlock()
	e.stopCompaction = nil
	e.diskBytes.Store(e.store.DiskBytes())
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
