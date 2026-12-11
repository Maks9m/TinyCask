package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/Maks9m/TinyCask/internal/storage"
)

// The background hint writer (DD 2.2.3, ARCHITECTURE §5.8): it writes
// seg_<id>.hint for every sealed segment without one, from the segment's
// bytes. A roll queues the segment it sealed; Open queues every sealed
// segment it found without a hint. The writer never takes the writer lock
// or KeyDir.mu, so it never blocks the commit path, a roll or Open
// (DD 2.2.3.1).

// segmentHintQueue holds the IDs of sealed segments waiting for a hint.
type segmentHintQueue struct {
	// mu guards pending. A leaf, like queueMu: a roll pushes under the
	// writer lock and nothing else is taken while it is held.
	mu      sync.Mutex
	pending []uint32
	// wake has room for one signal, so a push never blocks and a push
	// made while the writer is busy is not lost.
	wake chan struct{}
}

func newSegmentHintQueue() *segmentHintQueue {
	return &segmentHintQueue{wake: make(chan struct{}, 1)}
}

// push queues ids and wakes the writer. It never blocks.
func (q *segmentHintQueue) push(ids ...uint32) {
	if len(ids) == 0 {
		return
	}
	q.mu.Lock()
	q.pending = append(q.pending, ids...)
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default: // a signal is already waiting
	}
}

// pop takes the oldest queued ID.
func (q *segmentHintQueue) pop() (uint32, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.pending) == 0 {
		return 0, false
	}
	id := q.pending[0]
	q.pending = q.pending[1:]
	return id, true
}

// len returns how many IDs are queued.
func (q *segmentHintQueue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.pending)
}

// segmentHintLoop is the writer goroutine, started by startBackground
// after the active segment exists (DD 2.4.7). It writes every queued hint,
// then waits for the next push, until ctx ends: Close cancels ctx and waits
// for it (ARCHITECTURE §6). A hint being written when ctx ends is
// abandoned; the next Open queues its segment again (DD 2.2.3.4).
func (e *Engine) segmentHintLoop(ctx context.Context) {
	for {
		e.writeSegmentHints(ctx)
		select {
		case <-ctx.Done():
			return
		case <-e.segmentHints.wake:
		}
	}
}

// writeSegmentHints writes the hint of every queued segment, one at a
// time, until the queue is empty or ctx ends.
func (e *Engine) writeSegmentHints(ctx context.Context) {
	for ctx.Err() == nil {
		id, ok := e.segmentHints.pop()
		if !ok {
			return
		}
		e.writeSegmentHint(ctx, id)
		e.opts.hooks.afterSegmentHint()
	}
}

// writeSegmentHint writes one segment's hint (DD 2.2.3). A failure never
// touches data files, KeyDir or the engine's mode, except a failed fsync,
// which the store turns into read-only like any other (DD 2.2.3.4,
// DD 2.7.3). While the store refuses writes nothing is written. There is
// no caller to return to, so the outcome is logged here.
func (e *Engine) writeSegmentHint(ctx context.Context, id uint32) {
	if !e.store.Writable() {
		return
	}
	err := e.store.WriteSegmentHint(ctx, id)
	switch {
	case err == nil:
		return
	case ctx.Err() != nil:
		// Close stopped it; the next Open queues the segment again.
		return
	case errors.Is(err, storage.ErrFileNotFound):
		// A merge dropped the segment, and its hint with it (DD 2.2.3.5).
		return
	}
	name := storage.SegmentName(id)
	err = e.translateWrite(fmt.Errorf("engine: segment hint for %s: %w", name, err))
	if !e.store.Writable() {
		e.opts.Logger.Error("engine: segment hint fsync failed, the engine is read-only",
			"dir", e.dir, "segment", name, "err", err)
		return
	}
	e.opts.Logger.Warn("engine: segment hint not written, the next Open scans the segment",
		"dir", e.dir, "segment", name, "err", err)
}
