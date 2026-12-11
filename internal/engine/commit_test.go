package engine

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Commit path tests (DD 2.3.1, ARCHITECTURE §5.1). A batchGate makes a batch
// deterministic: a blocker Put holds the leader in afterAppend, the test
// queues requests behind it one by one, then releases them all at once. The
// blocker's batch is just the blocker, because it was cut before the hook.

const blockerKey = "blocker"

// batchGate holds the commit leader for one batch. Install it before Open.
type batchGate struct {
	armed   atomic.Bool // the next afterAppend holds
	held    chan struct{}
	release chan struct{}
}

func newBatchGate(opts *Options) *batchGate {
	g := &batchGate{
		held:    make(chan struct{}),
		release: make(chan struct{}),
	}
	opts.hooks.afterAppend = func() {
		if g.armed.CompareAndSwap(true, false) {
			close(g.held)
			<-g.release
		}
	}
	return g
}

// waitQueueLen waits until the commit queue holds exactly n requests. It
// polls the queue under queueMu, yielding between looks; the outcome never
// depends on timing, and the guard only turns a hang (a bug) into a failure.
func waitQueueLen(tb testing.TB, e *Engine, n int, msg string, args ...any) {
	tb.Helper()
	deadline := time.Now().Add(deadlockGuard)
	for {
		e.queueMu.Lock()
		got := len(e.queue)
		e.queueMu.Unlock()
		if got == n {
			return
		}
		if time.Now().After(deadline) {
			require.FailNowf(tb, "deadlock guard", "queue has %d requests, want %d: "+msg,
				append([]any{got, n}, args...)...)
		}
		runtime.Gosched()
	}
}

// run commits ops as one batch, in the order given, behind a blocker Put.
// arm runs while the blocker's frame has landed but before the batch
// starts; tests arm faults there. It returns each op's error and the
// blocker's.
func (g *batchGate) run(tb testing.TB, e *Engine, arm func(), ops ...func() error) (errs []error, blockerErr error) {
	tb.Helper()
	g.armed.Store(true)
	blocker := make(chan error, 1)
	go func() { blocker <- e.Put([]byte(blockerKey), []byte("b")) }()
	waitOrFail(tb, g.held, "the blocker never reached afterAppend")
	if arm != nil {
		arm()
	}

	// The blocker's batch was popped before its hook, so the queue is empty.
	results := make([]chan error, len(ops))
	for i, op := range ops {
		results[i] = make(chan error, 1)
		go func() { results[i] <- op() }()
		// One at a time, so the queue order is the order of ops.
		waitQueueLen(tb, e, i+1, "op %d never joined the queue", i)
	}
	close(g.release)

	blockerErr = recvOrFail(tb, blocker)
	for _, ch := range results {
		errs = append(errs, recvOrFail(tb, ch))
	}
	return errs, blockerErr
}

// waitOrFail waits for ch. The guard only turns a hang (a bug) into a
// failure; it never orders goroutines.
func waitOrFail(tb testing.TB, ch <-chan struct{}, msg string, args ...any) {
	tb.Helper()
	select {
	case <-ch:
	case <-time.After(deadlockGuard):
		require.FailNowf(tb, "deadlock guard", msg, args...)
	}
}

func recvOrFail(tb testing.TB, ch <-chan error) error {
	tb.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(deadlockGuard):
		require.FailNow(tb, "deadlock guard: a commit never returned")
		return nil
	}
}

func putOp(e *Engine, key, value string) func() error {
	return func() error { return e.Put([]byte(key), []byte(value)) }
}

func delOp(e *Engine, key string) func() error {
	return func() error { return e.Delete([]byte(key)) }
}

// opRuns compresses log entries to "<op>×<count>" runs of the op word, for
// the entries after mark that name a data file.
func opRuns(log []string, mark int) []string {
	var runs []string
	var last string
	n := 0
	flush := func() {
		if n > 0 {
			runs = append(runs, fmt.Sprintf("%s×%d", last, n))
		}
	}
	for _, entry := range log[mark:] {
		word, base, _ := strings.Cut(entry, " ")
		if _, ok, err := storage.ParseFileName(base); err != nil || !ok {
			continue
		}
		if word != last {
			flush()
			last, n = word, 0
		}
		n++
	}
	flush()
	return runs
}

// commitOptions are test options for the commit tests: large segments, so
// no roll adds fsyncs, and the given sync policy.
func commitOptions(policy SyncPolicy) Options {
	opts := testOptions(limits{})
	opts.MaxSegmentSize = DefaultMaxSegmentSize
	opts.Sync = policy
	return opts
}

// TestCommit_GroupSharesOneFsync (DD 2.3.1.4, DD 2.7): under SyncAlways ten
// queued Puts share one fsync, and KeyDir is applied only after it.
func TestCommit_GroupSharesOneFsync(t *testing.T) {
	fsys := simfs.New()
	opts := commitOptions(SyncAlways)
	g := newBatchGate(&opts)
	e := openTest(t, fsys, opts)

	var ops []func() error
	var keys []string
	for i := range 10 {
		keys = append(keys, numKey(i))
		ops = append(ops, putOp(e, numKey(i), "v"))
	}
	var seenBeforeSync []string
	arm := func() {
		// The first sync is the blocker's batch; the second is ours.
		fsys.OnNext(simfs.OpSync, func(string) {
			fsys.OnNext(simfs.OpSync, func(string) {
				for _, k := range keys {
					if _, err := e.Get([]byte(k)); err == nil {
						seenBeforeSync = append(seenBeforeSync, k)
					}
				}
			})
		})
	}
	mark := len(fsys.Log())
	errs, blockerErr := g.run(t, e, arm, ops...)

	require.NoError(t, blockerErr)
	for i, err := range errs {
		require.NoError(t, err, keys[i])
	}
	assert.Equal(t, []string{"write×1", "sync×1", "write×10", "sync×1"}, opRuns(fsys.Log(), mark),
		"one fsync per batch")
	assert.Empty(t, seenBeforeSync, "DD 2.3.1.5: readers see only durable data under SyncAlways")
	for _, k := range keys {
		assertValue(t, e, k, "v")
	}
	assertActiveSynced(t, e, fsys)
	checkInvariants(t, fsys, testDir, e)
}

// TestCommit_GroupCapsAt128Requests (DD 2.3.1.4, ARCHITECTURE §5.1 step 3).
func TestCommit_GroupCapsAt128Requests(t *testing.T) {
	fsys := simfs.New()
	opts := commitOptions(SyncAlways)
	g := newBatchGate(&opts)
	e := openTest(t, fsys, opts)

	h := newHistory()
	var ops []func() error
	for i := range 200 {
		k := fmt.Sprintf("key-%03d", i)
		h.live[k] = "v"
		ops = append(ops, putOp(e, k, "v"))
	}
	mark := len(fsys.Log())
	errs, blockerErr := g.run(t, e, nil, ops...)

	require.NoError(t, blockerErr)
	for _, err := range errs {
		require.NoError(t, err)
	}
	assert.Equal(t, []string{"write×1", "sync×1", "write×128", "sync×1", "write×72", "sync×1"},
		opRuns(fsys.Log(), mark))
	h.live[blockerKey] = "b"
	h.check(t, e)
}

// TestCommit_GroupCapsAt4MiB (DD 2.3.1.4, ARCHITECTURE §5.1 step 3): three 1 MiB frames
// fit in 4 MiB, a fourth would not.
func TestCommit_GroupCapsAt4MiB(t *testing.T) {
	fsys := simfs.New()
	opts := commitOptions(SyncAlways)
	g := newBatchGate(&opts)
	e := openTest(t, fsys, opts)

	big := strings.Repeat("m", int(DefaultMaxValueSize))
	require.LessOrEqual(t, 3*recordSize("big-0", big), int64(maxBatchBytes))
	require.Greater(t, 4*recordSize("big-0", big), int64(maxBatchBytes))
	var ops []func() error
	for i := range 5 {
		ops = append(ops, putOp(e, fmt.Sprintf("big-%d", i), big))
	}
	mark := len(fsys.Log())
	errs, blockerErr := g.run(t, e, nil, ops...)

	require.NoError(t, blockerErr)
	for _, err := range errs {
		require.NoError(t, err)
	}
	assert.Equal(t, []string{"write×1", "sync×1", "write×3", "sync×1", "write×2", "sync×1"},
		opRuns(fsys.Log(), mark))
}

// TestCommit_GroupFrameAboveByteCapStillCommits (ARCHITECTURE §5.1 step 3):
// a batch always takes at least one request, so one frame bigger than the
// 4 MiB batch cap is committed alone instead of waiting forever.
func TestCommit_GroupFrameAboveByteCapStillCommits(t *testing.T) {
	fsys := simfs.New()
	opts := commitOptions(SyncAlways)
	opts.MaxValueSize = maxBatchBytes + 1
	opts.MaxSegmentSize = 2 * maxBatchBytes
	e := openTest(t, fsys, opts)
	huge := strings.Repeat("h", maxBatchBytes+1)
	require.Greater(t, recordSize("huge", huge), int64(maxBatchBytes))

	done := make(chan error, 1)
	go func() { done <- e.Put([]byte("huge"), []byte(huge)) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(deadlockGuard): // turns a hang (the bug) into a failure
		t.Fatal("a frame above the batch cap was never committed")
	}
	assertValue(t, e, "huge", huge)
}

// TestCommit_GroupWithoutAlwaysHasNoBatchFsync: the other policies use the
// same path without the fsync step (ARCHITECTURE §5.1).
func TestCommit_GroupWithoutAlwaysHasNoBatchFsync(t *testing.T) {
	for _, policy := range []SyncPolicy{SyncInterval, SyncNever} {
		t.Run(policy.String(), func(t *testing.T) {
			fsys := simfs.New()
			opts := commitOptions(policy)
			g := newBatchGate(&opts)
			e := openTest(t, fsys, opts)

			mark := len(fsys.Log())
			errs, blockerErr := g.run(t, e, nil, putOp(e, "a", "1"), putOp(e, "b", "2"), delOp(e, "a"))
			require.NoError(t, blockerErr)
			assert.Equal(t, []error{nil, nil, nil}, errs)
			assert.Equal(t, []string{"write×4"}, opRuns(fsys.Log(), mark))
			assertValue(t, e, "b", "2")
			checkInvariants(t, fsys, testDir, e)
		})
	}
}

// TestCommit_GroupDeleteSeesEarlierBatchEntries (DD 2.3.1.3.2): a Delete's
// precondition counts the Puts and Deletes queued before it in its batch.
func TestCommit_GroupDeleteSeesEarlierBatchEntries(t *testing.T) {
	fsys := simfs.New()
	opts := commitOptions(SyncInterval)
	g := newBatchGate(&opts)
	e := openTest(t, fsys, opts)
	require.NoError(t, e.Put([]byte("old"), []byte("v")))

	errs, blockerErr := g.run(t, e, nil,
		putOp(e, "x", "1"), // x is new
		delOp(e, "x"),      // sees the Put above
		delOp(e, "x"),      // sees the Delete above: not found
		delOp(e, "old"),    // in KeyDir before the batch
		putOp(e, "old", "back"),
		delOp(e, "never"),
	)
	require.NoError(t, blockerErr)
	assert.Equal(t, []error{nil, nil, ErrKeyNotFound, nil, nil, ErrKeyNotFound}, errs)

	_, err := e.Get([]byte("x"))
	require.ErrorIs(t, err, ErrKeyNotFound)
	assertValue(t, e, "old", "back")
	assert.Equal(t, 1, countRecords(t, fsys, testDir, "x", storage.TypeDelete), "a refused Delete writes nothing")
	checkInvariants(t, fsys, testDir, e)
	require.NoError(t, e.Close())
	e = reopen(t, fsys, fsys, testDir, opts)
	assertValue(t, e, "old", "back")
}

// TestCommit_GroupFailedWriteMidBatch (DD 2.3.1.7): a failed write in the
// middle of a batch is truncated away and fails only its own request.
func TestCommit_GroupFailedWriteMidBatch(t *testing.T) {
	for _, policy := range []SyncPolicy{SyncAlways, SyncInterval} {
		t.Run(policy.String(), func(t *testing.T) {
			fsys := simfs.New()
			opts := commitOptions(policy)
			g := newBatchGate(&opts)
			e := openTest(t, fsys, opts)

			arm := func() { fsys.FailNthPartial(simfs.OpWrite, 2, simfs.ErrInjected, 7) }
			errs, blockerErr := g.run(t, e, arm, putOp(e, "a", "1"), putOp(e, "b", "2"), putOp(e, "c", "3"))

			require.NoError(t, blockerErr)
			require.NoError(t, errs[0])
			// Rolled back, still writable: the catch-all row (DD 2.3.3.4).
			requireTranslatedIO(t, errs[1], simfs.ErrInjected)
			requireOnlyEngineError(t, errs[1], ErrIO)
			require.NoError(t, errs[2])
			_, err := e.Get([]byte("b"))
			require.ErrorIs(t, err, ErrKeyNotFound)
			assertValue(t, e, "a", "1")
			assertValue(t, e, "c", "3")
			assert.False(t, e.Stats().ReadOnly)
			checkReadOnlyOwner(t, e)
			assert.Equal(t, recordSize(blockerKey, "b")+recordSize("a", "1")+recordSize("c", "3"),
				totalFileSize(t, fsys, testDir), "the torn prefix of b is gone")
			checkInvariants(t, fsys, testDir, e)
		})
	}
}

// TestCommit_GroupFailedTruncateFailsEveryWaiter (DD 2.3.1.7): when the
// truncate after a failed write fails, the store refuses writes, every
// request of the batch gets ErrReadOnly, and KeyDir is unchanged, even for
// the requests whose frames landed before the failure.
func TestCommit_GroupFailedTruncateFailsEveryWaiter(t *testing.T) {
	fsys := simfs.New()
	opts := commitOptions(SyncInterval)
	g := newBatchGate(&opts)
	e := openTest(t, fsys, opts)
	require.NoError(t, e.Put([]byte("k"), []byte("before")))

	arm := func() {
		fsys.FailNthPartial(simfs.OpWrite, 2, simfs.ErrInjected, 7)
		fsys.FailNth(simfs.OpTruncate, 1, nil)
	}
	errs, blockerErr := g.run(t, e, arm,
		putOp(e, "a", "1"), putOp(e, "b", "2"), putOp(e, "c", "3"), delOp(e, "k"), delOp(e, "absent"))

	require.NoError(t, blockerErr)
	for i, err := range errs {
		require.ErrorIs(t, err, ErrReadOnly, "request %d", i)
	}
	require.ErrorIs(t, errs[1], simfs.ErrInjected, "the failing request keeps its cause")
	require.ErrorIs(t, errs[0], simfs.ErrInjected,
		"a request that landed before the damage is refused with the damage as its cause (DD 2.3.1.7)")
	assert.True(t, e.Stats().ReadOnly)
	checkReadOnlyOwner(t, e)
	for _, k := range []string{"a", "b", "c"} {
		_, err := e.Get([]byte(k))
		require.ErrorIs(t, err, ErrKeyNotFound, k)
	}
	assertValue(t, e, "k", "before")
	assertValue(t, e, blockerKey, "b")
}

// TestCommit_GroupFailedSharedFsyncFailsEveryWaiter (DD 2.3.1.7, DD 2.3.3.1):
// a failed batch fsync makes every waiter get ErrReadOnly and leaves KeyDir
// unchanged; the outcome on disk is unknown.
func TestCommit_GroupFailedSharedFsyncFailsEveryWaiter(t *testing.T) {
	fsys := simfs.New()
	opts := commitOptions(SyncAlways)
	g := newBatchGate(&opts)
	e := openTest(t, fsys, opts)
	require.NoError(t, e.Put([]byte("k"), []byte("before")))
	statsBefore := e.Stats()

	// Sync 1 is the blocker's batch, sync 2 is the shared one.
	arm := func() { fsys.FailNth(simfs.OpSync, 2, nil) }
	mark := len(fsys.Log())
	errs, blockerErr := g.run(t, e, arm,
		putOp(e, "a", "1"), putOp(e, "k", "after"), delOp(e, "k"), putOp(e, "b", "2"))

	require.NoError(t, blockerErr)
	for i, err := range errs {
		require.ErrorIs(t, err, ErrReadOnly, "request %d", i)
		require.ErrorIs(t, err, simfs.ErrInjected, "request %d", i)
	}
	assert.Equal(t, []string{"write×1", "sync×1", "write×4"}, opRuns(fsys.Log(), mark),
		"one shared fsync, never retried")
	assert.True(t, e.Stats().ReadOnly)
	checkReadOnlyOwner(t, e)
	assertValue(t, e, "k", "before")
	for _, k := range []string{"a", "b"} {
		_, err := e.Get([]byte(k))
		require.ErrorIs(t, err, ErrKeyNotFound, k)
	}
	want := statsBefore
	want.Keys++ // the blocker
	want.LiveBytes += recordSize(blockerKey, "b")
	assert.Equal(t, want.Keys, e.Stats().Keys)
	assert.Equal(t, want.LiveBytes, e.Stats().LiveBytes)
}

// countRecords counts the records of type typ for key in every data file.
func countRecords(tb testing.TB, fsys *simfs.SimFS, dir, key string, typ storage.RecordType) int {
	tb.Helper()
	n := 0
	for _, base := range dataFiles(tb, fsys, dir) {
		data := readFile(tb, fsys, filepath.Join(dir, base))
		for off := 0; off < len(data); {
			rec, ok := checkerDecode(data, off)
			require.True(tb, ok, "%s offset %d", base, off)
			if string(rec.key) == key && rec.typ == typ {
				n++
			}
			off += rec.size
		}
	}
	return n
}
