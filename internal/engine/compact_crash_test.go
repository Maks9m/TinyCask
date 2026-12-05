package engine

import (
	"context"
	"fmt"
	"path/filepath"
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

// crashPoint is one place to crash: before the nth call of op (counted from
// the start of Compact), optionally tearing that call if it is a write.
type crashPoint struct {
	op   simfs.Op
	n    int    // 1-based call number of op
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

// crashPoints runs one reference merge and returns a crash point before
// every operation it logged, plus a torn variant of every write.
func crashPoints(t *testing.T) []crashPoint {
	t.Helper()
	fsys := simfs.New()
	opts := testOptions(limits{})
	buildCompactable(t, fsys, opts)
	e := openTest(t, fsys, opts)
	mark := len(fsys.Log())
	require.NoError(t, e.Compact(context.Background()))

	seen := make(map[simfs.Op]int)
	var points []crashPoint
	for _, entry := range fsys.Log()[mark:] {
		fields := strings.Fields(entry)
		op := simfs.Op(fields[0])
		seen[op]++
		p := crashPoint{op: op, n: seen[op], base: fields[1]}
		points = append(points, p)
		if op == simfs.OpWrite {
			p.torn = true
			points = append(points, p)
		}
	}
	require.Greater(t, len(points), 20, "the merge has many steps")
	hintSteps := make(map[simfs.Op]bool)
	for _, p := range points {
		if p.base == storage.HintTmpName(mergeOutputID) {
			hintSteps[p.op] = true
		}
	}
	// DD 3.4 property 7: the sweep covers every step of hint writing.
	for _, op := range []simfs.Op{simfs.OpCreate, simfs.OpWrite, simfs.OpSync, simfs.OpClose, simfs.OpRename} {
		require.True(t, hintSteps[op], "no crash point at %s of the hint", op)
	}
	return points
}

// armCrash crashes fsys at p: the nth call of p.op crashes the FS before it
// takes effect, or, if torn, applies part of the write and then crashes.
// fired reports whether it happened.
func armCrash(t *testing.T, fsys *simfs.SimFS, p crashPoint) (fired func() bool) {
	t.Helper()
	calls, hit := 0, false
	var hook func(name string)
	hook = func(name string) {
		calls++
		if calls < p.n {
			fsys.OnNext(p.op, hook)
			return
		}
		hit = true
		assert.Equal(t, p.base, filepath.Base(name), "the replay reached a different file than the reference run")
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

// TestCrash_InterruptedCompaction (DD 3.3 scenario 2; DD 2.4.2, DD 2.5.3,
// DD 2.5.4, DD 2.5.7, DD 2.7.2): for every write, sync, rename, remove and
// other logged step of one merge, hint writing included, and after its
// last step, crash there and restart three ways. The recovered engine
// equals the model and passes every reopen check; checkInvariants compares
// a KeyDir loaded from a surviving hint with a full scan (DD 3.4,
// property 7).
func TestCrash_InterruptedCompaction(t *testing.T) {
	points := crashPoints(t)
	// The extra point crashes after the merge has finished.
	for i := 0; i <= len(points); i++ {
		name := "after the merge"
		if i < len(points) {
			name = points[i].String()
		}
		for _, mode := range restartModes() {
			t.Run(name+"/"+mode.name, func(t *testing.T) {
				fsys := simfs.New()
				opts := testOptions(limits{})
				h := buildCompactable(t, fsys, opts)
				e, err := Open(fsys, testDir, opts)
				require.NoError(t, err)

				if i < len(points) {
					fired := armCrash(t, fsys, points[i])
					require.Error(t, e.Compact(context.Background()))
					require.True(t, fired(), "the crash point was reached")
					require.True(t, fsys.Crashed())
				} else {
					require.NoError(t, e.Compact(context.Background()))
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
