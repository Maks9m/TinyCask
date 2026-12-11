package engine

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Compaction alongside other work (DD 2.5.5, DD 2.3.2.5, ARCHITECTURE §6),
// and stopping it (DD 2.5.7, ARCHITECTURE §5.7).

// writesDuringMerge pauses a Compact at a compactor hook, makes a Put of an
// existing key, a Delete and a Put of a new key there, then lets the merge
// finish. Those writes must win over the copies (DD 2.5.5), before and
// after reopen.
func writesDuringMerge(t *testing.T, install func(*Options, func())) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	h := buildCompactable(t, fsys, opts)
	p := newPause(t)
	install(&opts, p.hook)
	e, err := Open(fsys, testDir, opts)
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { done <- e.Compact(context.Background()) }()
	waitOrFail(t, p.held, "the merge never reached its hook")
	h.put(t, e, numKey(0), "written during the merge")
	h.del(t, e, numKey(2))
	h.put(t, e, "fresh", "new key")
	p.release()
	require.NoError(t, recvOrFail(t, done))

	h.check(t, e)
	checkInvariants(t, fsys, testDir, e)
	require.NoError(t, e.Close())
	e = reopen(t, fsys, fsys, testDir, testOptions(limits{}))
	h.check(t, e)
}

// TestCompact_WritesDuringCopyWin (DD 2.5.5): writes made after the copy and
// before the swap keep their state; the swap skips those keys.
func TestCompact_WritesDuringCopyWin(t *testing.T) {
	writesDuringMerge(t, func(o *Options, hook func()) { o.hooks.afterCopy = hook })
}

// TestCompact_WritesAfterSwapWin (DD 2.5.5): writes made after the swap and
// before the drop land in the new active segment as usual.
func TestCompact_WritesAfterSwapWin(t *testing.T) {
	writesDuringMerge(t, func(o *Options, hook func()) { o.hooks.afterSwap = hook })
}

// TestCompact_SecondReturnsRunning (DD 2.5, "one merge at a time"): a
// Compact while another runs returns ErrCompactionRunning and changes
// nothing; the first one finishes normally.
func TestCompact_SecondReturnsRunning(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	h := buildCompactable(t, fsys, opts)
	p := newPause(t)
	opts.hooks.afterCopy = p.hook
	e := openTest(t, fsys, opts)
	t.Cleanup(p.release)

	done := make(chan error, 1)
	go func() { done <- e.Compact(context.Background()) }()
	waitOrFail(t, p.held, "the first merge never reached afterCopy")
	active := activeID(t, e)
	requireOnlyEngineError(t, e.Compact(context.Background()), ErrCompactionRunning)
	assert.Equal(t, active, activeID(t, e), "the refused merge did not roll")
	p.release()
	require.NoError(t, recvOrFail(t, done))
	require.NoError(t, e.Compact(context.Background()), "the next merge may start")
	h.check(t, e)
}

// TestGetDuringCompact_RetriesAfterDrop (DD 2.3.2.5): a Get that looked up
// an entry in an input file before the merge dropped that file gets
// ErrFileNotFound from the store, looks up again and finds the copy.
func TestGetDuringCompact_RetriesAfterDrop(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	h := buildCompactable(t, fsys, opts)
	p := newPause(t)
	opts.hooks.afterLookup = p.hook
	e := openTest(t, fsys, opts)
	t.Cleanup(p.release)
	key := numKey(15)
	old, ok := e.keydir.Get([]byte(key))
	require.True(t, ok)

	got := make(chan []byte, 1)
	errs := make(chan error, 1)
	go func() {
		v, err := e.Get([]byte(key))
		got <- v
		errs <- err
	}()
	waitOrFail(t, p.held, "Get never reached afterLookup")
	require.NoError(t, e.Compact(context.Background()))
	_, err := e.store.ReadAt(old.FileID, 0, 1)
	require.ErrorIs(t, err, storage.ErrFileNotFound, "the looked-up file is gone")
	p.release()

	require.NoError(t, recvOrFail(t, errs))
	assert.Equal(t, h.live[key], string(<-got))
}

// TestCompact_StressMatchesModel (DD 2.5.5, DD 2.6): writers, deleters and
// readers run while merges repeat. Each writer owns its keys, so the final
// state is known; it must match before and after reopen.
func TestCompact_StressMatchesModel(t *testing.T) {
	const (
		writers  = 4
		readers  = 2
		keysEach = 8
		rounds   = 150
	)
	fsys := simfs.New()
	opts := testOptions(limits{})
	e, err := Open(fsys, testDir, opts)
	require.NoError(t, err)
	rng := testRand(t)
	seeds := make([]uint64, writers)
	for i := range seeds {
		seeds[i] = rng.Uint64()
	}
	key := func(w, k int) string { return fmt.Sprintf("w%d-k%d", w, k) }

	models := make([]map[string]string, writers)
	var writing, others sync.WaitGroup
	var stop atomic.Bool
	for w := range writers {
		models[w] = make(map[string]string)
		writing.Go(func() { stressWriter(t, e, seeds[w], w, keysEach, rounds, key, models[w]) })
	}
	for r := range readers {
		others.Go(func() {
			for i := 0; !stop.Load(); i++ {
				k := key(i%writers, (i/writers+r)%keysEach)
				v, err := e.Get([]byte(k))
				if err != nil {
					assertOnlyEngineError(t, err, ErrKeyNotFound)
					continue
				}
				assert.True(t, strings.HasPrefix(string(v), k+"="), "%s holds %q", k, v)
			}
		})
	}
	var merges atomic.Int64
	others.Go(func() {
		for !stop.Load() {
			if assert.NoError(t, e.Compact(context.Background())) {
				merges.Add(1)
			}
		}
	})
	writing.Wait()
	stop.Store(true)
	others.Wait()
	require.NoError(t, e.Compact(context.Background()))
	t.Logf("merges=%d", merges.Load()+1)

	h := newHistory()
	for w := range writers {
		for k := range keysEach {
			if v, ok := models[w][key(w, k)]; ok {
				h.live[key(w, k)] = v
			} else {
				h.gone[key(w, k)] = true
			}
		}
	}
	h.check(t, e)
	checkInvariants(t, fsys, testDir, e)
	require.NoError(t, e.Close())
	e = reopen(t, fsys, fsys, testDir, opts)
	h.check(t, e)
}

// stressWriter puts and deletes its own keys and records the last
// acknowledged state of each in model.
func stressWriter(t *testing.T, e *Engine, seed uint64, w, keys, rounds int,
	key func(w, k int) string, model map[string]string) {
	rng := rngFromSeed(seed)
	for i := range rounds {
		k := key(w, rng.IntN(keys))
		if rng.IntN(4) == 0 {
			err := e.Delete([]byte(k))
			if err == nil {
				delete(model, k)
			} else {
				assertOnlyEngineError(t, err, ErrKeyNotFound)
			}
			continue
		}
		v := fmt.Sprintf("%s=%d-%s", k, i, strings.Repeat("x", rng.IntN(120)))
		if assert.NoError(t, e.Put([]byte(k), []byte(v))) {
			model[k] = v
		}
	}
}

// TestCompact_CancelStopsMerge (DD 2.5.7): canceling ctx during the copy
// stops the merge at the next record, removes its .tmp and leaves the
// engine writable and unchanged.
func TestCompact_CancelStopsMerge(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	h := buildCompactable(t, fsys, opts)
	e := openTest(t, fsys, opts)
	m := activeID(t, e) + 1
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fsys.OnNext(simfs.OpWrite, func(string) { cancel() }) // the first .tmp write
	mark := len(fsys.Log())

	err := e.Compact(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, countOps(fsys.Log()[mark:], "write "+mergedTmpName(m)),
		"the merge stopped right after the write in progress")
	requireNoCompactLeftovers(t, e, fsys, m)
	h.check(t, e)
	h.put(t, e, "after", "cancel")
	require.NoError(t, e.Compact(context.Background()), "the merge can be retried")
	h.check(t, e)
}

// TestCompact_CloseStopsMerge (DD 2.5.7, ARCHITECTURE §5.7 step 1): Close during a
// merge cancels it; Compact returns ErrClosed, Close succeeds, the .tmp is
// removed and the data is unchanged after reopen.
func TestCompact_CloseStopsMerge(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	h := buildCompactable(t, fsys, opts)
	e, err := Open(fsys, testDir, opts)
	require.NoError(t, err)
	m := activeID(t, e) + 1
	closed := make(chan error, 1)
	fsys.OnNext(simfs.OpWrite, func(string) {
		go func() { closed <- e.Close() }()
		waitClosedMarked(t, e)
	})
	mark := len(fsys.Log())

	err = e.Compact(context.Background())
	requireOnlyEngineError(t, err, ErrClosed)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, recvOrFail(t, closed))
	assert.Equal(t, 1, countOps(fsys.Log()[mark:], "write "+mergedTmpName(m)))
	assert.NotContains(t, mustList(t, fsys, testDir), mergedTmpName(m))
	assert.NotContains(t, mustList(t, fsys, testDir), mergedName(m))

	e = reopen(t, fsys, fsys, testDir, opts)
	h.check(t, e)
}

// TestCompact_ConcurrentCloseWaitsForTheFirst (ARCHITECTURE §5.7): while a
// merge holds the first Close, a second Close waits for it, so when the
// second returns, LOCK is free and the directory can be reopened.
func TestCompact_ConcurrentCloseWaitsForTheFirst(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	h := buildCompactable(t, fsys, opts)
	p := newPause(t)
	opts.hooks.afterCopy = p.hook
	e, err := Open(fsys, testDir, opts)
	require.NoError(t, err)

	compacted := make(chan error, 1)
	go func() { compacted <- e.Compact(context.Background()) }()
	waitOrFail(t, p.held, "the merge never reached afterCopy")
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- e.Close() }()
	waitClosedMarked(t, e)
	go func() { second <- e.Close() }()
	p.release()

	require.NoError(t, recvOrFail(t, second))
	requireLockFree(t, fsys, testDir)
	require.NoError(t, recvOrFail(t, first))
	requireOnlyEngineError(t, recvOrFail(t, compacted), ErrClosed)
	e = reopen(t, fsys, fsys, testDir, opts)
	h.check(t, e)
}

// TestCompact_CloseWaitsForRunningMerge (ARCHITECTURE §5.7 step 2): Close
// does not return while a merge is still inside its work. The merge is held
// at afterCopy; Close must reach its wait for running merges, and returns
// only after the merge, released, has stopped with ErrClosed.
func TestCompact_CloseWaitsForRunningMerge(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	h := buildCompactable(t, fsys, opts)
	p := newPause(t)
	opts.hooks.afterCopy = p.hook
	e, err := Open(fsys, testDir, opts)
	require.NoError(t, err)

	compacted := make(chan error, 1)
	go func() { compacted <- e.Compact(context.Background()) }()
	waitOrFail(t, p.held, "the merge never reached afterCopy")
	closeDone := make(chan error, 1)
	go func() { closeDone <- e.Close() }()
	waitCloseWaitsForMerges(t, closeDone)
	p.release()

	requireOnlyEngineError(t, recvOrFail(t, compacted), ErrClosed)
	require.NoError(t, recvOrFail(t, closeDone))
	e = reopen(t, fsys, fsys, testDir, opts)
	h.check(t, e)
}

// waitCloseWaitsForMerges waits until some goroutine is blocked in Close's
// wait for running merges (a WaitGroup.Wait called by close), read from the
// goroutine stacks. It fails at once if Close returns first. The guard only
// turns a hang into a failure.
func waitCloseWaitsForMerges(tb testing.TB, closeDone <-chan error) {
	tb.Helper()
	deadline := time.Now().Add(deadlockGuard)
	buf := make([]byte, 1<<20)
	for {
		select {
		case err := <-closeDone:
			require.FailNow(tb, "Close returned while a merge was still running", "Close: %v", err)
		default:
		}
		if closeBlockedInWait(string(buf[:runtime.Stack(buf, true)])) {
			return
		}
		if time.Now().After(deadline) {
			require.FailNow(tb, "deadlock guard: Close never reached its wait for running merges")
		}
		runtime.Gosched()
	}
}

// closeBlockedInWait reports whether a goroutine dump has a frame of
// sync.(*WaitGroup).Wait whose caller is the engine's close. Each frame is
// a function line followed by a tab-indented file:line.
func closeBlockedInWait(dump string) bool {
	lines := strings.Split(dump, "\n")
	for i, l := range lines {
		if !strings.HasPrefix(l, "sync.(*WaitGroup).Wait(") {
			continue
		}
		for _, caller := range lines[i+1:] {
			if !strings.HasPrefix(caller, "\t") {
				if strings.Contains(caller, "/internal/engine.(*Engine).close(") {
					return true
				}
				break
			}
		}
	}
	return false
}

// TestCompact_SimultaneousCallersRunOneMerge (DD 2.5: at most one merge at
// a time): eight Compact calls released together, many rounds. In each
// round the first merge is held at afterCopy until the seven others have
// returned, so a second merge, if one started, is in flight beside it and
// is seen. Every round must run exactly one merge; the others get
// ErrCompactionRunning. The overlap needs the check and the set of the
// single-flight flag to interleave, so it is a stress test, but the oracle
// is exact.
func TestCompact_SimultaneousCallersRunOneMerge(t *testing.T) {
	const rounds, callers = 400, 8
	type round struct {
		returned atomic.Int32
		others   chan struct{} // closed when callers-1 have returned
		overlap  chan struct{} // closed when a second merge is in flight
		once     sync.Once
	}
	var cur atomic.Pointer[round]
	var inflight, maxInflight atomic.Int32
	opts := testOptions(limits{})
	opts.hooks.afterCopy = func() {
		r := cur.Load()
		if n := inflight.Add(1); n > 1 {
			maxInflight.Store(n)
			r.once.Do(func() { close(r.overlap) })
		}
		defer inflight.Add(-1)
		select {
		case <-r.others:
		case <-r.overlap:
		case <-time.After(deadlockGuard):
		}
	}
	e := openTest(t, simfs.New(), opts)
	h := newHistory()
	for i := range 6 {
		h.put(t, e, numKey(i), "v")
	}

	for i := 0; i < rounds && maxInflight.Load() <= 1; i++ {
		r := &round{others: make(chan struct{}), overlap: make(chan struct{})}
		cur.Store(r)
		start := make(chan struct{})
		var merges atomic.Int32
		var wg sync.WaitGroup
		for range callers {
			wg.Go(func() {
				<-start
				err := e.Compact(context.Background())
				switch {
				case err == nil:
					merges.Add(1)
				case errors.Is(err, ErrCompactionRunning):
					if r.returned.Add(1) == callers-1 {
						close(r.others)
					}
				default:
					assert.NoError(t, err)
				}
			})
		}
		close(start)
		wg.Wait()
		require.EqualValues(t, 1, merges.Load(), "round %d: merges that ran", i)
	}
	assert.LessOrEqual(t, maxInflight.Load(), int32(1), "two merges ran at the same time")
	h.check(t, e)
}

// TestCompact_CanceledBeforeStart: a ctx that is already done returns at
// once without rolling.
func TestCompact_CanceledBeforeStart(t *testing.T) {
	e, fsys := openSim(t)
	require.NoError(t, e.Put([]byte("k"), []byte("v")))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	before := fsys.Log()
	require.ErrorIs(t, e.Compact(ctx), context.Canceled)
	assert.Equal(t, before, fsys.Log())
}

// requireNoCompactLeftovers checks a stopped merge left no compact_<m> file
// and the engine writable.
func requireNoCompactLeftovers(tb testing.TB, e *Engine, fsys vfs.FS, m uint32) {
	tb.Helper()
	names := mustList(tb, fsys, testDir)
	assert.NotContains(tb, names, mergedTmpName(m))
	assert.NotContains(tb, names, mergedName(m))
	assert.False(tb, e.Stats().ReadOnly)
}

// rngFromSeed gives one goroutine its own source, drawn from testRand.
func rngFromSeed(seed uint64) *rand.Rand {
	return rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
}

// waitClosedMarked waits until Close has set closed and left the critical
// section that also cancels the merge. It polls, yielding between looks;
// the guard only turns a hang into a failure.
func waitClosedMarked(tb testing.TB, e *Engine) {
	tb.Helper()
	deadline := time.Now().Add(deadlockGuard)
	for !e.closed.Load() {
		if time.Now().After(deadline) {
			assert.Fail(tb, "deadlock guard: Close never marked the engine closed")
			return
		}
		runtime.Gosched()
	}
	e.mu.Lock()
	e.mu.Unlock() //nolint:staticcheck // SA2001: an empty critical section waits for markClosed to finish
}

func countOps(log []string, entry string) int {
	n := 0
	for _, op := range log {
		if op == entry {
			n++
		}
	}
	return n
}
