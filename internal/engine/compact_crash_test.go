package engine

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Scenario 2 of DD 3.3, "Interrupted Compaction": a crash at every point of
// one merge, as a process crash, a power loss, and a power loss after a
// completed restart. Compaction never changes the logical state, so every
// case must recover exactly the history written before it, deleted keys
// included (no resurrection, DD 2.5 safety rules).

// tornWriteOffset is how far into a record a torn write stops: inside the
// header, so the cut record is never whole.
const tornWriteOffset = 10

// mergeOutputID is M for the merge of a fresh buildCompactable directory:
// its four segments roll to 6, reserving 5.
const mergeOutputID = 5

// crashPoint is one place to crash: before the nth call of op on file base
// (counted from the start of Compact), optionally tearing that call if it
// is a write. Counting per file keeps the point fixed when a call that
// takes no effect, such as removing a segment hint that was never written
// (DD 2.2.3.5), runs in between: SimFS logs only calls that took effect.
type crashPoint struct {
	op   simfs.Op
	n    int    // 1-based number of the call of op on base
	base string // the file the reference run's call touched
	torn bool
}

func (c crashPoint) String() string {
	kind := "before"
	if c.torn {
		kind = "torn"
	}
	return fmt.Sprintf("%s %s #%d %s", kind, c.op, c.n, c.base)
}

// crashMerge is one merge the sweep crashes: setup builds the directory
// and opens it (the same way every time, so the call counts match), run
// starts the merge, and hintTmp names the merge's .hint.tmp.
type crashMerge struct {
	name    string
	setup   func(t *testing.T, fsys *simfs.SimFS, opts Options) (*Engine, *history)
	run     func(e *Engine) error
	hintTmp string
	// dropsSegmentHints: the inputs have segment hints, which the merge
	// deletes with them (DD 2.2.3.5, DD 2.5.6).
	dropsSegmentHints bool
}

// crashMerges are the merges of scenario 2: a full merge, a step on a
// middle window with older and newer files outside it, the older ones
// holding stale PUTs of keys deleted in the window (DD 3.3), and a full
// merge whose inputs have segment hints, deleted with them (DD 2.2.3.5).
func crashMerges(t *testing.T) []crashMerge {
	full := crashMerge{
		name: "full merge",
		setup: func(t *testing.T, fsys *simfs.SimFS, opts Options) (*Engine, *history) {
			h := buildCompactable(t, fsys, opts)
			e, err := Open(fsys, testDir, opts)
			require.NoError(t, err)
			return e, h
		},
		run:     func(e *Engine) error { return e.Compact(context.Background()) },
		hintTmp: mergedHintTmpName(mergeOutputID),
	}
	var window []uint32
	step := crashMerge{
		name: "middle step",
		setup: func(t *testing.T, fsys *simfs.SimFS, opts Options) (*Engine, *history) {
			h := buildCompactable(t, fsys, opts)
			e, err := Open(fsys, testDir, opts)
			require.NoError(t, err)
			h.put(t, e, "late", "after the window")
			forceRoll(t, e) // a newer sealed file after the window
			window = innerWindowIDs(t, e)
			return e, h
		},
		run: func(e *Engine) error {
			_, err := mergeWindow(e, window...)
			return err
		},
	}
	// The reference run fixes the step's output name for the hint check.
	fsys := simfs.New()
	e, _ := step.setup(t, fsys, testOptions(limits{}))
	job, err := mergeWindow(e, window...)
	require.NoError(t, err)
	require.False(t, job.CleanPredecessors, "the oldest file holds stale PUTs")
	require.NoError(t, e.Close())
	step.hintTmp = job.OutputName().WithKind(storage.KindHintTmp).String()
	hinted := crashMerge{
		name: "full merge of hinted segments",
		setup: func(t *testing.T, fsys *simfs.SimFS, opts Options) (*Engine, *history) {
			e, h := full.setup(t, fsys, opts)
			writeSegmentHints(t, e)
			require.NotEmpty(t, segmentHintFiles(t, fsys, testDir))
			return e, h
		},
		run:               full.run,
		hintTmp:           full.hintTmp,
		dropsSegmentHints: true,
	}
	return []crashMerge{full, step, hinted}
}

// crashPoints runs one reference merge and returns a crash point before
// every operation it logged, plus a torn variant of every write.
func crashPoints(t *testing.T, m crashMerge) []crashPoint {
	t.Helper()
	fsys := simfs.New()
	// Interval with no tick: nothing is synced but what the merge syncs.
	opts := testOptions(limits{}, withSync(SyncInterval))
	e, _ := m.setup(t, fsys, opts)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	mark := len(fsys.Log())
	require.NoError(t, m.run(e))

	seen := make(map[string]int)
	var points []crashPoint
	for _, entry := range fsys.Log()[mark:] {
		fields := strings.Fields(entry)
		op := simfs.Op(fields[0])
		seen[fields[0]+" "+fields[1]]++
		p := crashPoint{op: op, n: seen[fields[0]+" "+fields[1]], base: fields[1]}
		points = append(points, p)
		if op == simfs.OpWrite {
			p.torn = true
			points = append(points, p)
		}
	}
	require.Greater(t, len(points), 10, "the merge has many steps")
	hintSteps := make(map[simfs.Op]bool)
	for _, p := range points {
		if p.base == m.hintTmp {
			hintSteps[p.op] = true
		}
	}
	// DD 3.4 property 7: the sweep covers every step of hint writing.
	for _, op := range []simfs.Op{simfs.OpCreate, simfs.OpWrite, simfs.OpSync, simfs.OpClose, simfs.OpRename} {
		require.True(t, hintSteps[op], "no crash point at %s of the hint", op)
	}
	if m.dropsSegmentHints {
		removes := slices.ContainsFunc(points, func(p crashPoint) bool {
			name, ok, err := storage.ParseFileName(p.base)
			return p.op == simfs.OpRemove && err == nil && ok && name.Kind == storage.KindSegmentHint
		})
		require.True(t, removes, "no crash point between the removes of the inputs' segment hints")
	}
	return points
}

// armCrash crashes fsys at p: the nth call of p.op on p.base crashes the
// FS before it takes effect, or, if torn, applies part of the write and
// then crashes. fired reports whether it happened.
func armCrash(t *testing.T, fsys *simfs.SimFS, p crashPoint) (fired func() bool) {
	t.Helper()
	calls, hit := 0, false
	var hook func(name string)
	hook = func(name string) {
		if filepath.Base(name) == p.base {
			calls++
		}
		if calls < p.n {
			fsys.OnNext(p.op, hook)
			return
		}
		hit = true
		if p.torn {
			fsys.TearAt(fsys.BytesWritten() + tornWriteOffset)
			return
		}
		fsys.Crash()
	}
	fsys.OnNext(p.op, hook)
	return func() bool { return hit }
}

// restartModes are the three ways scenario 2 restarts after the crash.
func restartModes() []struct {
	name    string
	restart func(t *testing.T, fsys *simfs.SimFS, opts Options, h *history)
} {
	return []struct {
		name    string
		restart func(t *testing.T, fsys *simfs.SimFS, opts Options, h *history)
	}{
		{"process crash", func(_ *testing.T, fsys *simfs.SimFS, _ Options, _ *history) {
			fsys.Restart(simfs.KeepAll)
		}},
		{"power loss", func(_ *testing.T, fsys *simfs.SimFS, _ Options, _ *history) {
			fsys.Restart(simfs.LoseUnsynced)
		}},
		{"power loss after restart", func(t *testing.T, fsys *simfs.SimFS, opts Options, h *history) {
			// Recovery runs to completion, then the power fails before
			// anything else is synced: what recovery did must be durable.
			fsys.Restart(simfs.KeepAll)
			e, err := Open(fsys, testDir, opts)
			require.NoError(t, err)
			checkInvariants(t, fsys, testDir, e)
			h.check(t, e)
			fsys.Crash()
			assert.Error(t, e.Close(), "every handle died in the crash")
			fsys.Restart(simfs.LoseUnsynced)
		}},
	}
}

// TestCrash_InterruptedCompaction (DD 3.3 scenario 2; DD 2.4.2, DD 2.5.2,
// DD 2.5.3, DD 2.5.4, DD 2.5.6, DD 2.5.7, DD 2.7.2, DD 2.2.3.5): for a full
// merge, a step on a middle window and a full merge of hinted segments
// (whose hints must never be trusted once their segment is gone), at
// every write, sync, rename, remove
// (including between the window's deletions) and other logged step, hint
// writing included, and after the last step, crash there and restart three
// ways. The recovered engine equals the model, no deleted key comes back,
// and every reopen check passes; checkInvariants compares a KeyDir loaded
// from a surviving hint with a full scan, and checkCounters the file
// counters with a recount (DD 3.4, properties 7 and 9).
func TestCrash_InterruptedCompaction(t *testing.T) {
	for _, m := range crashMerges(t) {
		points := crashPoints(t, m)
		// The extra point crashes after the merge has finished.
		for i := 0; i <= len(points); i++ {
			name := "after the merge"
			if i < len(points) {
				name = points[i].String()
			}
			for _, mode := range restartModes() {
				t.Run(m.name+"/"+name+"/"+mode.name, func(t *testing.T) {
					fsys := simfs.New()
					// The reference run's policy, so its log is this run's.
					opts := testOptions(limits{}, withSync(SyncInterval))
					e, h := m.setup(t, fsys, opts)

					if i < len(points) {
						fired := armCrash(t, fsys, points[i])
						require.Error(t, m.run(e))
						require.True(t, fired(), "the crash point was reached")
						require.True(t, fsys.Crashed())
					} else {
						require.NoError(t, m.run(e))
						fsys.Crash()
					}
					assert.Error(t, e.Close(), "every handle died in the crash")

					mode.restart(t, fsys, opts, h)
					e = reopen(t, fsys, fsys, testDir, opts)
					h.check(t, e)
				})
			}
		}
	}
}
