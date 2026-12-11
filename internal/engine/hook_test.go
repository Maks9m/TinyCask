package engine

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Hook tests (ARCHITECTURE §6): each pauses one goroutine at one hook so a
// second goroutine interleaves there on purpose.

// pause is a hook that holds the first goroutine to reach it until release.
type pause struct {
	first   atomic.Bool
	held    chan struct{}
	hook    func()
	release func() // idempotent
}

func newPause(tb testing.TB) *pause {
	p := &pause{held: make(chan struct{})}
	p.first.Store(true)
	ch := make(chan struct{})
	p.release = sync.OnceFunc(func() { close(ch) })
	p.hook = func() {
		if p.first.CompareAndSwap(true, false) {
			close(p.held)
			<-ch
		}
	}
	// A failing test must not leave the paused goroutine holding the
	// writer lock while Close waits for it.
	tb.Cleanup(p.release)
	return p
}

// TestHook_AfterEnqueueOneRequestLeads (DD 2.3.1 steps 2 and 6): Put A has
// joined the empty queue and is held before it leads; Put B joins behind
// it. Whether a request leads is fixed when it joins, so A leads a batch
// that takes B too. If the check were made later, both would see a queue
// of two and wait for a leader that never comes: the test then fails at
// its deadline and names the stuck commit.
func TestHook_AfterEnqueueOneRequestLeads(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	p := newPause(t)
	opts.afterEnqueue = p.hook
	opts.Sync = SyncAlways // one fsync per batch shows the batch
	e, err := Open(fsys, testDir, opts)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, e.Close()) })
	t.Cleanup(p.release)
	mark := len(fsys.Log())

	a := make(chan error, 1)
	go func() { a <- e.Put([]byte("a"), []byte("A")) }()
	waitOrFail(t, p.held, "Put A never joined the queue")
	b := make(chan error, 1)
	go func() { b <- e.Put([]byte("b"), []byte("B")) }()
	waitQueueLen(t, e, 2, "Put B never joined the queue behind A")
	p.release()

	deadline := time.After(deadlockGuard)
	for _, w := range []struct {
		name string
		done chan error
	}{{"Put A", a}, {"Put B", b}} {
		select {
		case err := <-w.done:
			require.NoError(t, err, w.name)
		case <-deadline:
			require.FailNowf(t, "commit stuck", "%s never returned: no request of the queue leads", w.name)
		}
	}
	s1 := storage.SegmentName(1)
	assert.Equal(t, []string{"write " + s1, "write " + s1, "sync " + s1}, fsys.Log()[mark:],
		"A leads one batch with B in it: two appends, one fsync")
	assertValue(t, e, "a", "A")
	assertValue(t, e, "b", "B")
}

// requireWriterLockHeld checks the writer lock is held by the paused
// goroutine: the step it paused at must sit inside the one critical section
// (DD 2.3.1.5).
func requireWriterLockHeld(tb testing.TB, e *Engine) {
	tb.Helper()
	if e.mu.TryLock() {
		e.mu.Unlock()
		require.FailNow(tb, "the writer lock was released inside the commit path")
	}
}

// TestHook_AfterAppendSameKeyPuts (DD 2.3.1.5; catches sabotage 12): Put A
// is paused between its append and its KeyDir update. Put B of the same key
// queues behind it and must not overtake: KeyDir ends at B, the last record
// in the log, before and after reopen.
func TestHook_AfterAppendSameKeyPuts(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	p := newPause(t)
	opts.afterAppend = p.hook
	e, err := Open(fsys, testDir, opts)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, e.Close()) })
	t.Cleanup(p.release) // cleanups run in reverse: release, then Close

	a := make(chan error, 1)
	go func() { a <- e.Put([]byte("k"), []byte("A")) }()
	waitOrFail(t, p.held, "Put A never reached afterAppend")
	requireWriterLockHeld(t, e)

	// A's batch was popped before its hook, so B alone is queued.
	b := make(chan error, 1)
	go func() { b <- e.Put([]byte("k"), []byte("B")) }()
	waitQueueLen(t, e, 1, "Put B never joined the queue")
	p.release()
	require.NoError(t, recvOrFail(t, a))
	require.NoError(t, recvOrFail(t, b))

	assertValue(t, e, "k", "B")
	checkInvariants(t, fsys, testDir, e) // KeyDir points at the key's last record
	require.NoError(t, e.Close())
	assertValue(t, reopen(t, fsys, fsys, testDir, testOptions(limits{})), "k", "B")
}

// TestHook_AfterDeleteCheckSameKeyDeletes (DD 2.3.1.3.2; catches sabotages
// 17 and 18): Delete 1 is paused between its "key exists" check and its
// append. Delete 2 of the same key must see the result: exactly one succeeds
// and exactly one tombstone is written.
func TestHook_AfterDeleteCheckSameKeyDeletes(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	p := newPause(t)
	opts.afterDeleteCheck = p.hook
	e, err := Open(fsys, testDir, opts)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, e.Close()) })
	t.Cleanup(p.release)
	require.NoError(t, e.Put([]byte("k"), []byte("v")))

	d1 := make(chan error, 1)
	go func() { d1 <- e.Delete([]byte("k")) }()
	waitOrFail(t, p.held, "Delete 1 never reached afterDeleteCheck")
	requireWriterLockHeld(t, e)

	// Delete 1's batch was popped before its hook, so Delete 2 alone is queued.
	d2 := make(chan error, 1)
	go func() { d2 <- e.Delete([]byte("k")) }()
	waitQueueLen(t, e, 1, "Delete 2 never joined the queue")
	p.release()
	err1, err2 := recvOrFail(t, d1), recvOrFail(t, d2)

	require.NoError(t, err1)
	require.ErrorIs(t, err2, ErrKeyNotFound)
	assert.Equal(t, 1, countRecords(t, fsys, testDir, "k", storage.TypeDelete), "exactly one tombstone")
	checkInvariants(t, fsys, testDir, e)
	require.NoError(t, e.Close())
	_, err = reopen(t, fsys, fsys, testDir, testOptions(limits{})).Get([]byte("k"))
	require.ErrorIs(t, err, ErrKeyNotFound)
}

// lookupSetup writes key k twice so the first copy is in sealed segment 1
// and the second in segment 2, then points KeyDir back at the first copy,
// as a compaction's reader would see it before the swap.
func lookupSetup(tb testing.TB, opts Options) (e *Engine, fsys *simfs.SimFS) {
	tb.Helper()
	fsys = simfs.New()
	e = openTest(tb, fsys, opts)
	value := strings.Repeat("v", fillValueLen+len("fill")-len("k")) // fills segment 1 exactly
	require.NoError(tb, e.Put([]byte("k"), []byte(value)))
	entry1, ok := e.keydir.Get([]byte("k"))
	require.True(tb, ok)
	require.NoError(tb, e.Put([]byte("k"), []byte(value))) // rolls
	entry2, ok := e.keydir.Get([]byte("k"))
	require.True(tb, ok)
	require.Equal(tb, uint32(1), entry1.FileID)
	require.Equal(tb, uint32(2), entry2.FileID)
	e.keydir.Put([]byte("k"), entry1)
	return e, fsys
}

// TestHook_AfterLookupRetriesDroppedFile (DD 2.3.2.5): segment 1 is dropped
// between Get's lookup and its read, and KeyDir moves to segment 2, as a
// compaction would do. Get looks up again and returns the value.
func TestHook_AfterLookupRetriesDroppedFile(t *testing.T) {
	opts := testOptions(limits{})
	var calls atomic.Int32
	var e *Engine // set before the first Get; the hook runs in Get's goroutine
	opts.afterLookup = func() {
		if calls.Add(1) == 1 {
			require.NoError(t, e.store.Drop([]uint32{1}))
			moveKeyToFile(t, e, "k", 2)
		}
	}
	e, fsys := lookupSetup(t, opts)

	got, err := e.Get([]byte("k"))
	require.NoError(t, err)
	assert.Len(t, got, fillValueLen+len("fill")-len("k"))
	assert.Equal(t, int32(2), calls.Load(), "one retry")
	// Not checkInvariants: a bare Drop skips compaction's diskBytes recount.
	assert.Equal(t, []string{storage.SegmentName(2)}, dataFiles(t, fsys, testDir))
}

// TestHook_AfterLookupThreeMissesIsCorrupt (DD 2.3.2.5, ARCHITECTURE §8):
// the file is dropped after the first lookup and KeyDir never moves, so
// every attempt misses; after the third, Get returns ErrCorrupt.
func TestHook_AfterLookupThreeMissesIsCorrupt(t *testing.T) {
	opts := testOptions(limits{})
	var calls atomic.Int32
	var e *Engine // set before the first Get; the hook runs in Get's goroutine
	opts.afterLookup = func() {
		if calls.Add(1) == 1 {
			require.NoError(t, e.store.Drop([]uint32{1}))
		}
	}
	e, _ = lookupSetup(t, opts)

	_, err := e.Get([]byte("k"))
	require.ErrorIs(t, err, ErrCorrupt)
	require.ErrorIs(t, err, storage.ErrFileNotFound, "the cause stays in the chain")
	assert.Equal(t, int32(maxGetAttempts), calls.Load())
}

// moveKeyToFile points key at its record in fileID, found by the checker's
// own decoder.
func moveKeyToFile(tb testing.TB, e *Engine, key string, fileID uint32) {
	tb.Helper()
	entry, ok := e.keydir.Get([]byte(key))
	require.True(tb, ok)
	entry.FileID = fileID
	// Both copies are the first record of their segment, at the same offset.
	e.keydir.Put([]byte(key), entry)
}
