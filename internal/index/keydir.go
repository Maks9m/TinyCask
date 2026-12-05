package index

import (
	"errors"
	"fmt"
	"sync"
)

// Entry is where a key's newest record lives (ARCHITECTURE §4). Record
// offset and size are derived by storage helpers, not stored.
type Entry struct {
	FileID      uint32
	ValueSize   uint32
	ValueOffset int64  // offset of the value's first byte in the file
	Timestamp   uint64 // informational; ordering is by (FileID, offset)
}

// KeyDir maps each live key to its Entry. Safe for concurrent use; it
// never does I/O, so its lock is never held across disk work (ARCHITECTURE §6).
// Callers follow the lock order writer → KeyDir → Store.
type KeyDir struct {
	// mu protects index.
	mu    sync.RWMutex
	index map[string]Entry
}

// New returns an empty KeyDir.
func New() *KeyDir {
	return &KeyDir{index: make(map[string]Entry)}
}

// Get returns the entry for key and whether it exists.
func (kd *KeyDir) Get(key []byte) (Entry, bool) {
	kd.mu.RLock()
	defer kd.mu.RUnlock()
	e, ok := kd.index[string(key)] // no allocation for a map lookup
	return e, ok
}

// Put sets the entry for key and returns the previous one, if any. The key is
// copied, so the caller may reuse its slice.
func (kd *KeyDir) Put(key []byte, e Entry) (prev Entry, existed bool) {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	k := string(key) // copy: the map must not alias the caller's slice
	prev, existed = kd.index[k]
	kd.index[k] = e
	return prev, existed
}

// Delete removes key and returns the removed entry, if any.
func (kd *KeyDir) Delete(key []byte) (prev Entry, existed bool) {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	prev, existed = kd.index[string(key)]
	if existed {
		delete(kd.index, string(key))
	}
	return prev, existed
}

// Len returns the number of keys.
func (kd *KeyDir) Len() int {
	kd.mu.RLock()
	defer kd.mu.RUnlock()
	return len(kd.index)
}

// UpdateIf sets key to e only if key exists and cond(current) is true, and
// reports whether it did. Absent keys are never inserted: in the compactor's
// swap (ARCHITECTURE §5.5) they were deleted during the merge.
//
// cond runs under the write lock: keep it fast and don't call back into KeyDir.
func (kd *KeyDir) UpdateIf(key []byte, cond func(current Entry) bool, e Entry) bool {
	kd.mu.Lock()
	defer kd.mu.Unlock()
	cur, ok := kd.index[string(key)]
	if !ok || !cond(cur) {
		return false
	}
	kd.index[string(key)] = e // copies the key
	return true
}

// MaxBatch is the most conditional swaps UpdateIfBatch applies under one
// Lock, so a compaction swap never blocks Get for long (DD 2.5.5).
const MaxBatch = 1024

// ErrBatchTooLarge reports an UpdateIfBatch call with more than MaxBatch
// items. It is a caller bug: the compactor splits its swaps into batches.
var ErrBatchTooLarge = errors.New("index: batch too large")

// Swap is one conditional update for UpdateIfBatch: point Key at To if its
// current entry is still the record From describes.
type Swap struct {
	Key  []byte
	From Entry // the entry the copy was made from
	To   Entry // the copy's entry
}

// SameRecord reports whether a and b point at the same record: the same
// (FileID, ValueOffset). The other fields follow from the record.
func SameRecord(a, b Entry) bool {
	return a.FileID == b.FileID && a.ValueOffset == b.ValueOffset
}

// UpdateIfBatch applies every item under one Lock and returns how many it
// changed (ARCHITECTURE §4). An item applies only if its key's current entry
// is exactly From's record (SameRecord). Absent keys are never inserted, and
// a key whose entry moved keeps it: in the compactor's swap that is a Put or
// Delete made after the copy, and it wins (DD 2.5.5). The match must be
// exact: a step does not roll, so the active segment's ID may be below the
// output's and an "older file" condition would overwrite new writes.
//
// onSwap, if not nil, is told each item that applied, under the write lock:
// keep it to arithmetic and don't call back into KeyDir.
//
// More than MaxBatch items change nothing and return ErrBatchTooLarge, so
// one call never holds the lock for more than MaxBatch keys.
func (kd *KeyDir) UpdateIfBatch(items []Swap, onSwap func(Swap)) (int, error) {
	if len(items) > MaxBatch {
		return 0, fmt.Errorf("%w: %d items, limit %d", ErrBatchTooLarge, len(items), MaxBatch)
	}
	kd.mu.Lock()
	defer kd.mu.Unlock()
	changed := 0
	for _, it := range items {
		cur, ok := kd.index[string(it.Key)]
		if !ok || !SameRecord(cur, it.From) {
			continue
		}
		kd.index[string(it.Key)] = it.To // copies the key
		changed++
		if onSwap != nil {
			onSwap(it)
		}
	}
	return changed, nil
}
