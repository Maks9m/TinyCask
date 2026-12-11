package engine

import (
	"cmp"
	"errors"
	"fmt"
	"slices"

	"github.com/Maks9m/TinyCask/internal/index"
	"github.com/Maks9m/TinyCask/internal/storage"
)

// Commit batch caps (ARCHITECTURE §5.1 step 3). A leader always takes at
// least one request, so a frame bigger than maxBatchBytes still commits.
const (
	maxBatchRequests = 128
	maxBatchBytes    = 4 << 20 // 4 MiB of frames
)

// request is one Put or Delete on its way through the commit queue
// (ARCHITECTURE §5.1). The caller fills op, key and frame; the leader fills
// the rest. key is the caller's slice: the caller blocks in commit until the
// request is done, and KeyDir copies the key, so nothing retains it.
type request struct {
	op    storage.RecordType
	key   []byte
	frame []byte
	// entry is the KeyDir entry a PUT will get; the leader sets FileID and
	// ValueOffset once the frame has landed.
	entry index.Entry

	cause error // why the leader refused or failed it, before translation
	err   error // the result the caller gets
	// wake gets true when this request must lead the next batch, false when
	// a leader has finished it. Written once, buffered so the sender never
	// blocks; err is set before the send.
	wake chan bool
}

// commit runs r through the commit queue and returns its result. The first
// request in an empty queue leads; the others wait until a leader finishes
// them or hands them the lead (DD 2.3.1 steps 2 and 6).
func (e *Engine) commit(r *request) error {
	r.wake = make(chan bool, 1)
	e.queueMu.Lock()
	e.queue = append(e.queue, r)
	leader := len(e.queue) == 1
	e.queueMu.Unlock()
	e.opts.hooks.afterEnqueue()

	if !leader && !<-r.wake {
		return r.err
	}
	// r is the head of the queue, so the batch lead pops includes it.
	e.lead()
	return r.err
}

// lead processes one batch under the writer lock, then wakes every request
// in it and hands the lead to the new head of the queue, if any.
func (e *Engine) lead() {
	batch, next := e.commitBatch()
	for _, r := range batch {
		r.wake <- false
	}
	if next != nil {
		next.wake <- true
	}
}

// commitBatch is lead's critical section: it pops and runs one batch under
// the writer lock, released by defer before any request is woken.
func (e *Engine) commitBatch() (batch []*request, next *request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	batch, next = e.popBatch()
	e.runBatchLocked(batch)
	return batch, next
}

// popBatch takes requests from the head of the queue, up to the caps, and
// returns the head of what is left. e.mu must be held; queueMu is taken
// inside it and nothing else (ARCHITECTURE §6: queueMu is a leaf).
func (e *Engine) popBatch() (batch []*request, next *request) {
	e.queueMu.Lock()
	defer e.queueMu.Unlock()
	n, size := 0, 0
	for n < len(e.queue) && n < maxBatchRequests {
		f := len(e.queue[n].frame)
		if n > 0 && size+f > maxBatchBytes {
			break
		}
		size += f
		n++
	}
	// Clone: the queue's array is reused by later appends.
	batch = slices.Clone(e.queue[:n])
	e.queue = slices.Delete(e.queue, 0, n)
	if len(e.queue) > 0 {
		next = e.queue[0]
	}
	return batch, next
}

// runBatchLocked is the single commit path (DD 2.3.1 steps 3-7): for each
// request in queue order, mode check → precondition → roll → append; then
// one fsync for the batch under SyncAlways; then KeyDir, in queue order, only
// if the store still takes writes. It sets every request's err. e.mu must be
// held for the whole call, so the log order and the KeyDir order agree
// (DD 2.3.1.5).
func (e *Engine) runBatchLocked(batch []*request) {
	// overlay: whether each key written earlier in this batch is live, so a
	// Delete sees the batch's own Puts and Deletes (DD 2.3.1.3.2).
	overlay := make(map[string]bool)
	var written []*request
	var damage error // the first error that left the store refusing writes
	for _, r := range batch {
		if r.cause = e.writableLocked(); r.cause != nil {
			continue
		}
		if r.op == storage.TypeDelete {
			if !e.liveLocked(r.key, overlay) {
				r.cause = ErrKeyNotFound
				continue
			}
			e.opts.hooks.afterDeleteCheck()
		}
		if r.cause = e.appendLocked(r); r.cause != nil {
			if damage == nil && !e.store.Writable() {
				damage = r.cause
			}
			continue
		}
		e.opts.hooks.afterAppend()
		overlay[string(r.key)] = r.op == storage.TypePut
		written = append(written, r)
	}
	if err := e.syncBatchLocked(written); err != nil && damage == nil {
		damage = err
	}

	// One read of the store's state decides both KeyDir and every result,
	// so a batch is either applied and acknowledged or neither.
	writable := e.store.Writable()
	if writable {
		for _, r := range written {
			e.applyLocked(r.key, r.op, r.entry)
		}
	}
	for _, r := range batch {
		r.err = batchResult(r.cause, damage, writable)
	}
}

// batchResult is a request's engine error. If the store refuses writes after
// the batch, no request of it was acknowledged, so every one that was not
// refused for a stronger reason gets ErrReadOnly with the damage inside
// (DD 2.3.1.7, DD 2.3.3.2-3). damage is nil if another goroutine (the
// interval sync) damaged the store.
func batchResult(cause, damage error, writable bool) error {
	if !writable && (cause == nil || errors.Is(cause, ErrKeyNotFound)) {
		cause = cmp.Or(damage, storage.ErrStoreDamaged)
	}
	return translateAt(cause, writable)
}

// appendLocked rolls if needed, appends r's frame and records where it
// landed. A failed append was already truncated by Store.Append; a failed
// truncate or seal leaves the store refusing writes. e.mu must be held.
func (e *Engine) appendLocked(r *request) error {
	if err := e.maybeRollLocked(int64(len(r.frame))); err != nil {
		return fmt.Errorf("engine: roll: %w", err)
	}
	fileID, off, err := e.store.Append(r.frame)
	if err != nil {
		return fmt.Errorf("engine: append: %w", err)
	}
	// On disk now, even if the batch fsync fails: diskBytes and the file's
	// Size follow the file, KeyDir follows the outcome.
	e.diskBytes.Add(int64(len(r.frame)))
	e.files.of(fileID).Size += int64(len(r.frame))
	r.entry.FileID = fileID
	r.entry.ValueOffset = storage.ValueOffset(off, len(r.key))
	return nil
}

// syncBatchLocked is the one fsync per batch under SyncAlways (DD 2.3.1.4).
// Records sealed by a roll mid-batch were synced by the roll. A failure
// damages the store; fsync is never retried (DD 2.7.3). e.mu must be held.
func (e *Engine) syncBatchLocked(written []*request) error {
	if e.opts.Sync != SyncAlways || len(written) == 0 {
		return nil
	}
	if err := e.store.SyncActive(); err != nil {
		return fmt.Errorf("engine: sync batch: %w", err)
	}
	return nil
}

// maybeRollLocked rolls if n more bytes would pass MaxSegmentSize. Empty
// segments never roll, so an oversized record lands alone. The next ID
// comes from the engine's counter, which a step may have advanced past the
// active segment (ARCHITECTURE §6). e.mu must be held.
func (e *Engine) maybeRollLocked(n int64) error {
	_, size, ok := e.store.Active()
	if !ok {
		return storage.ErrNoActiveSegment
	}
	if size == 0 || size+n <= e.opts.MaxSegmentSize {
		return nil
	}
	return e.rollLocked()
}

// writableLocked returns why writes are refused, or nil: ErrClosed first,
// then ErrReadOnly (DD 2.3.3.2). Read-only is the store's state, not the
// engine's (ARCHITECTURE §6). e.mu must be held.
func (e *Engine) writableLocked() error {
	if e.closed.Load() {
		return ErrClosed
	}
	if !e.store.Writable() {
		return fmt.Errorf("%w: %w", ErrReadOnly, storage.ErrStoreDamaged)
	}
	return nil
}

// liveLocked reports whether key has a live value, counting the batch's
// earlier requests in overlay. e.mu must be held.
func (e *Engine) liveLocked(key []byte, overlay map[string]bool) bool {
	if live, ok := overlay[string(key)]; ok {
		return live
	}
	_, ok := e.keydir.Get(key)
	return ok
}

// applyLocked updates KeyDir, liveBytes and the file counters together
// (ARCHITECTURE §4): a PUT points key at entry and moves its size into Live
// of entry's file, a DELETE removes key and adds the tombstone's size to
// Tomb of entry's file; either way the replaced entry's size leaves Live of
// its file. entry.FileID is where the record lies, for both kinds. The
// commit leader, replay and hint loading call it. e.mu must be held, or the
// engine not yet shared (Open).
func (e *Engine) applyLocked(key []byte, op storage.RecordType, entry index.Entry) {
	var (
		prev    index.Entry
		existed bool
		added   int64
	)
	switch op {
	case storage.TypePut:
		prev, existed = e.keydir.Put(key, entry)
		added = storage.RecordSize(len(key), entry.ValueSize)
		e.files.of(entry.FileID).Live += added
	case storage.TypeDelete:
		prev, existed = e.keydir.Delete(key)
		e.files.of(entry.FileID).Tomb += storage.RecordSize(len(key), 0)
	}
	if existed {
		size := storage.RecordSize(len(key), prev.ValueSize)
		added -= size
		e.files.of(prev.FileID).Live -= size
	}
	e.liveBytes.Add(added)
}
