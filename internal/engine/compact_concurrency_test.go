package engine

import (
	"context"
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
	writesDuringMerge(t, func(o *Options, hook func()) { o.afterCopy = hook })
}

// TestCompact_WritesAfterSwapWin: writes made after the swap and before the
// drop land in the new active segment as usual.
func TestCompact_WritesAfterSwapWin(t *testing.T) {
	writesDuringMerge(t, func(o *Options, hook func()) { o.afterSwap = hook })
}

// TestCompact_SecondReturnsRunning (DD 2.5, "one merge at a time"): a
// Compact while another runs returns ErrCompactionRunning and changes
// nothing; the first one finishes normally.
func TestCompact_SecondReturnsRunning(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	h := buildCompactable(t, fsys, opts)
	p := newPause(t)
	opts.afterCopy = p.hook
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
	opts.afterLookup = p.hook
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
	assert.Equal(t, 1, countOps(fsys.Log()[mark:], "write "+storage.CompactTmpName(m)),
		"the merge stopped right after the write in progress")
	requireNoCompactLeftovers(t, e, fsys, m)
	h.check(t, e)
	h.put(t, e, "after", "cancel")
	require.NoError(t, e.Compact(context.Background()), "the merge can be retried")
	h.check(t, e)
}

// TestCompact_CloseStopsMerge (ARCHITECTURE §5.7 step 1): Close during a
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
	assert.Equal(t, 1, countOps(fsys.Log()[mark:], "write "+storage.CompactTmpName(m)))
	assert.NotContains(t, mustList(t, fsys, testDir), storage.CompactTmpName(m))
	assert.NotContains(t, mustList(t, fsys, testDir), storage.CompactName(m))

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
	opts.afterCopy = p.hook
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
	assert.NotContains(tb, names, storage.CompactTmpName(m))
	assert.NotContains(tb, names, storage.CompactName(m))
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
