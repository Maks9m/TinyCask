package engine

import (
	"bytes"
	"context"
	"errors"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"

	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// DD 3.4 properties 9 and 10 (incremental compaction) with rapid.

// drawWindowIDs draws any non-empty run of adjacent sealed files, in replay
// order, or nil if there is no sealed file.
func drawWindowIDs(rt *rapid.T, e *Engine) []uint32 {
	sealed := e.store.SealedFiles()
	if len(sealed) == 0 {
		return nil
	}
	start := rapid.IntRange(0, len(sealed)-1).Draw(rt, "window start")
	n := rapid.IntRange(1, len(sealed)-start).Draw(rt, "window length")
	ids := make([]uint32, n)
	for i, f := range sealed[start : start+n] {
		ids[i] = f.ID
	}
	return ids
}

// requireModel requires Get to agree with model for every key the
// properties use.
func requireModel(rt *rapid.T, e *Engine, model map[string][]byte) {
	for _, key := range propKeysOf(e) {
		got, err := e.Get([]byte(key))
		if want, live := model[key]; live {
			require.NoError(rt, err, key)
			require.True(rt, bytes.Equal(want, got), "%s: got %q, want %q", key, got, want)
		} else {
			require.ErrorIs(rt, err, ErrKeyNotFound, "%s must stay deleted", key)
		}
	}
}

// crashOps are the operations a merge's crash point may be drawn at.
var crashOps = []simfs.Op{simfs.OpCreate, simfs.OpWrite, simfs.OpSync, simfs.OpRename, simfs.OpSyncDir, simfs.OpRemove}

// armDrawnCrash arms a crash at the nth call of a drawn operation, torn for
// a write if drawn so. A point the merge never reaches never fires; Restart
// disarms it.
func armDrawnCrash(rt *rapid.T, fsys *simfs.SimFS) {
	op := rapid.SampledFrom(crashOps).Draw(rt, "crash op")
	n := rapid.IntRange(1, 6).Draw(rt, "crash call")
	torn := op == simfs.OpWrite && rapid.Bool().Draw(rt, "torn")
	calls := 0
	var hook func(string)
	hook = func(string) {
		if calls++; calls < n {
			fsys.OnNext(op, hook)
			return
		}
		if torn {
			fsys.TearAt(fsys.BytesWritten() + tornWriteOffset)
			return
		}
		fsys.Crash()
	}
	fsys.OnNext(op, hook)
}

// drawRestart restarts fsys after a crash as a process crash or a power
// loss (losing all unsynced bytes, or keeping a random prefix of them), and
// reports whether it was a power loss.
func drawRestart(rt *rapid.T, fsys *simfs.SimFS) (powerLoss bool) {
	switch rapid.IntRange(0, 2).Draw(rt, "restart kind") {
	case 0:
		fsys.Restart(simfs.KeepAll)
		return false
	case 1:
		fsys.Restart(simfs.LoseUnsynced)
	default:
		seed := rapid.Uint64().Draw(rt, "prefix seed")
		fsys.Restart(simfs.KeepUnsyncedPrefix(rand.New(rand.NewPCG(seed, seed))))
	}
	return true
}

// matchesModel reports whether Get agrees with model for every key.
func matchesModel(e *Engine, model map[string][]byte) bool {
	for _, key := range propKeysOf(e) {
		got, err := e.Get([]byte(key))
		want, live := model[key]
		switch {
		case live && (err != nil || !bytes.Equal(want, got)):
			return false
		case !live && !errors.Is(err, ErrKeyNotFound):
			return false
		}
	}
	return true
}

// requirePrefix is the oracle of DD 2.7.1 after a restart: a process crash
// keeps every acknowledged op; a power loss leaves the model of some prefix
// of ops no shorter than durable, the ops acknowledged when the last
// durability point (a roll, a merge's commit, or each op under SyncAlways)
// was passed. It returns the ops that survived.
func requirePrefix(rt *rapid.T, e *Engine, ops []propOp, durable int, powerLoss bool) []propOp {
	if !powerLoss {
		requireModel(rt, e, replay(ops))
		return ops
	}
	for k := len(ops); k >= durable; k-- {
		if matchesModel(e, replay(ops[:k])) {
			return ops[:k]
		}
	}
	require.Failf(rt, "no prefix", "after a power loss the state is no prefix of the %d ops from %d on", len(ops), durable)
	return nil
}

// TestProperty_IncrementalAnyWindow is DD 3.4 property 9 (DD 2.5): for a random
// history and any window, with or without clean predecessors, a merge does
// not change Get's answer for any key and no deleted key comes back; the
// file counters equal a recount from the files; and the same holds after a
// restart of either kind, and after a crash at a random point of the merge,
// between the window's deletions included. Every sync policy is drawn, and
// writes after the merge may be unsynced at a restart: a process crash keeps
// them all, a power loss leaves a prefix of the history no older than the
// last durability point (DD 2.7.1).
func TestProperty_IncrementalAnyWindow(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		tb := rapidTB{TB: t, rt: rt}
		fsys := simfs.New()
		opts := propOptions(rt)
		opts.Sync = syncPolicyGen().Draw(rt, "sync")
		e, err := Open(fsys, testDir, opts)
		require.NoError(rt, err)
		var ops []propOp
		durable := 0 // ops[:durable] survive a power loss
		rounds := rapid.IntRange(1, 4).Draw(rt, "rounds")
		for round := range rounds {
			ops = append(ops, drawHistory(rt, e)...)
			forceRoll(tb, e) // the whole history is sealed (synced) and can be in a window
			durable = len(ops)
			ids := drawWindowIDs(rt, e)
			crash := rapid.Bool().Draw(rt, "crash")
			if crash {
				armDrawnCrash(rt, fsys)
			}
			_, err := mergeWindow(e, ids...)
			if !crash || !fsys.Crashed() {
				require.NoError(rt, err, "round %d: window %v", round, ids)
				requireModel(rt, e, replay(ops))
				checkCounters(tb, fsys, testDir, e)
				checkLiveSum(tb, e)
				// Not with a crash armed: a point the merge did not reach
				// would fire in these writes.
				if !crash && rapid.Bool().Draw(rt, "writes after the merge") {
					ops = append(ops, drawHistory(rt, e)...)
				}
				if opts.Sync == SyncAlways {
					durable = len(ops)
				}
			}
			if crash || rapid.Bool().Draw(rt, "restart") {
				if !fsys.Crashed() {
					fsys.Crash() // a crash point the merge did not reach: crash after it
				}
				require.Error(rt, e.Close())
				powerLoss := drawRestart(rt, fsys)
				e = reopenOnce(tb, fsys, opts)
				checkCounters(tb, fsys, testDir, e)
				ops = requirePrefix(rt, e, ops, durable, powerLoss)
			}
		}
		require.NoError(rt, e.Close())
		e = reopenOnce(tb, fsys, opts)
		checkCounters(tb, fsys, testDir, e)
		requireModel(rt, e, replay(ops))
		require.NoError(rt, e.Close())
	})
}

// drawCounters draws the counters of up to 8 sealed files, each consistent
// (Live + Tomb ≤ Size), with small sizes so windows tie and fill budgets.
func drawCounters(rt *rapid.T) []fileCounters {
	n := rapid.IntRange(0, 8).Draw(rt, "files")
	files := make([]fileCounters, n)
	for i := range files {
		size := rapid.Int64Range(0, 400).Draw(rt, "size")
		live := rapid.Int64Range(0, size).Draw(rt, "live")
		tomb := rapid.Int64Range(0, size-live).Draw(rt, "tomb")
		files[i] = fileCounters{Size: size, Live: live, Tomb: tomb}
	}
	return files
}

// bruteForceWindow restates DD 2.5.8 window by window, independently of
// selectWindow: every admissible window, then the best by (largest R,
// smallest size, lowest start, shortest).
func bruteForceWindow(files []fileCounters, maxBytes int64, ratio float64) (best windowChoice, ok bool) {
	for start := range files {
		clean := true
		for _, f := range files[:start] {
			clean = clean && f.Size-f.Live-f.Tomb == 0
		}
		for end := start + 1; end <= len(files); end++ {
			var r, size int64
			for _, f := range files[start:end] {
				size += f.Size
				if clean {
					r += f.Size - f.Live
				} else {
					r += f.Size - f.Live - f.Tomb
				}
			}
			admissible := (size <= maxBytes || end-start == 1) && r > 0 && float64(r) >= ratio*float64(size)
			if !admissible {
				continue
			}
			c := windowChoice{Start: start, End: end, Clean: clean, Reclaim: r, Size: size}
			if !ok || r > best.Reclaim || (r == best.Reclaim && size < best.Size) {
				best, ok = c, true
			}
		}
	}
	return best, ok
}

// TestProperty_WindowPolicyIsOptimal is the pure half of DD 3.4 property
// 10: on random file counters the chosen window is admissible, no other
// admissible window reclaims more (it equals a brute-force restatement of
// DD 2.5.8, ties included), and neither of its end files is a non-empty
// file that reclaims nothing, since dropping it would keep R(W) with less
// size.
func TestProperty_WindowPolicyIsOptimal(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		files := drawCounters(rt)
		maxBytes := rapid.Int64Range(1, 1200).Draw(rt, "budget")
		ratio := rapid.SampledFrom([]float64{0.1, 0.25, 0.5, 0.75, 1}).Draw(rt, "ratio")

		got, ok := selectWindow(files, maxBytes, ratio)
		want, wantOK := bruteForceWindow(files, maxBytes, ratio)
		require.Equal(rt, wantOK, ok, "an admissible window exists iff one is chosen")
		if !ok {
			return
		}
		require.Equal(rt, want, got)
		reclaims := func(f fileCounters) int64 {
			if got.Clean {
				return f.Size - f.Live
			}
			return f.Size - f.Live - f.Tomb
		}
		// An empty file ties on both R and size, and "the oldest" may keep
		// it: rewriting it writes nothing.
		for _, edge := range []fileCounters{files[got.Start], files[got.End-1]} {
			require.True(rt, reclaims(edge) > 0 || edge.Size == 0,
				"an end file %+v that reclaims nothing would only add size", edge)
		}
	})
}

// TestProperty_IncrementalStepsTerminate is the engine half of DD 3.4
// property 10 (DD 2.5.8): after a random history, CompactStep repeated without new
// writes ends; every step writes at most (1−r)/r bytes per byte it frees,
// i.e. its output is at most (1−r) of its window; and the answers to Get
// never change, also after a reopen (from segment hints) following each step.
func TestProperty_IncrementalStepsTerminate(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		tb := rapidTB{TB: t, rt: rt}
		fsys := simfs.New()
		opts := propOptions(rt)
		opts.CompactRatio = rapid.SampledFrom([]float64{0.25, 0.5, 0.75}).Draw(rt, "ratio")
		opts.CompactMaxBytes = rapid.Int64Range(64, 4096).Draw(rt, "budget")
		e, err := Open(fsys, testDir, opts)
		require.NoError(rt, err)
		defer func() { require.NoError(rt, e.Close()) }()
		var ops []propOp
		for range rapid.IntRange(1, 3).Draw(rt, "histories") {
			ops = append(ops, drawHistory(rt, e)...)
			forceRoll(tb, e)
		}
		model := replay(ops)

		const maxSteps = 1000
		steps := 0
		for ; steps < maxSteps; steps++ {
			before := fileSizes(tb, fsys)
			ran, err := e.CompactStep(context.Background())
			require.NoError(rt, err)
			if !ran {
				break
			}
			after := fileSizes(tb, fsys)
			var window, written int64
			for name, size := range before {
				if _, kept := after[name]; !kept {
					window += size
				}
			}
			for name, size := range after {
				if _, old := before[name]; !old {
					written += size
				}
			}
			require.Positive(rt, window, "a step removes its window")
			freed := window - written
			require.LessOrEqual(rt, float64(written)*opts.CompactRatio, (1-opts.CompactRatio)*float64(freed)+1e-6,
				"step %d wrote %d bytes to free %d (r = %v)", steps, written, freed, opts.CompactRatio)
			requireModel(rt, e, model)
			// A step's dropped tombstone shows only after a restart, when
			// replay meets the older PUT it hid (DD 2.5.2).
			require.NoError(rt, e.Close())
			e, err = Open(fsys, testDir, opts)
			require.NoError(rt, err)
			requireModel(rt, e, model)
			writeSegmentHints(tb, e)
		}
		require.Less(rt, steps, maxSteps, "steps without new writes end")
		checkCounters(tb, fsys, testDir, e)
	})
}

// fileSizes maps every data file in testDir to its size.
func fileSizes(tb testing.TB, fsys *simfs.SimFS) map[string]int64 {
	tb.Helper()
	out := make(map[string]int64)
	for _, name := range dataFiles(tb, fsys, testDir) {
		out[name] = fileSize(tb, fsys, testDir, name)
	}
	return out
}
