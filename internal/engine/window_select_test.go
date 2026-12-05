package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Window selection and CompactStep (DD 2.5.8). Names contain "Window" or
// "Incremental" for the G6b verification command.

func fc(size, live, tomb int64) fileCounters { return fileCounters{Size: size, Live: live, Tomb: tomb} }

// TestWindow_Select (DD 2.5.8): selectWindow keeps the admissible windows
// (ΣSize ≤ budget or a single file; R(W) > 0 and R(W) ≥ r·ΣSize, with
// tombstones counted only under clean predecessors) and picks the largest
// R(W), then the smallest ΣSize, then the oldest. A non-empty file without
// garbage is never a window alone nor at its edge, but a window is adjacent
// files, so one between two garbage files is rewritten to free both.
func TestWindow_Select(t *testing.T) {
	cases := []struct {
		name     string
		files    []fileCounters
		maxBytes int64
		ratio    float64
		want     *windowChoice // nil: no admissible window
	}{
		{"no sealed file", nil, 1000, 0.5, nil},
		{"no garbage", []fileCounters{fc(100, 100, 0), fc(100, 100, 0)}, 1000, 0.5, nil},
		{"empty files reclaim nothing", []fileCounters{fc(0, 0, 0), fc(0, 0, 0)}, 1000, 0.5, nil},
		{"below the ratio", []fileCounters{fc(100, 60, 0)}, 1000, 0.5, nil},
		{"at the ratio", []fileCounters{fc(100, 50, 0)}, 1000, 0.5,
			&windowChoice{Start: 0, End: 1, Clean: true, Reclaim: 50, Size: 100}},
		{"budget caps the window; equal R and size: the oldest",
			[]fileCounters{fc(100, 0, 0), fc(100, 0, 0), fc(100, 0, 0)}, 200, 0.5,
			&windowChoice{Start: 0, End: 2, Clean: true, Reclaim: 200, Size: 200}},
		{"a single file over the budget is admissible",
			[]fileCounters{fc(1000, 0, 0)}, 100, 0.5,
			&windowChoice{Start: 0, End: 1, Clean: true, Reclaim: 1000, Size: 1000}},
		{"a big file is not combined past the budget",
			[]fileCounters{fc(1000, 0, 0), fc(10, 0, 0)}, 100, 0.5,
			&windowChoice{Start: 0, End: 1, Clean: true, Reclaim: 1000, Size: 1000}},
		{"clean predecessors: tombstones count",
			[]fileCounters{fc(100, 100, 0), fc(100, 0, 100)}, 1000, 0.5,
			&windowChoice{Start: 1, End: 2, Clean: true, Reclaim: 100, Size: 100}},
		{"a stale PUT before the window: its tombstones do not count",
			[]fileCounters{fc(100, 50, 0), fc(100, 0, 100)}, 150, 0.5,
			&windowChoice{Start: 0, End: 1, Clean: true, Reclaim: 50, Size: 100}},
		{"the window from the first file reclaims the tombstones too",
			[]fileCounters{fc(100, 50, 0), fc(100, 0, 100)}, 1000, 0.5,
			&windowChoice{Start: 0, End: 2, Clean: true, Reclaim: 150, Size: 200}},
		{"dirty window: only stale PUTs count (20 < 0.3·100; with Tomb it would be 100)",
			[]fileCounters{fc(100, 50, 0), fc(100, 100, 0), fc(100, 0, 80)}, 100, 0.3,
			&windowChoice{Start: 0, End: 1, Clean: true, Reclaim: 50, Size: 100}},
		{"dirty window with stale PUTs and tombstones",
			[]fileCounters{fc(100, 100, 0), fc(100, 40, 0), fc(100, 20, 30)}, 100, 0.5,
			&windowChoice{Start: 1, End: 2, Clean: true, Reclaim: 60, Size: 100}},
		{"after a dirty file, R excludes Tomb",
			[]fileCounters{fc(100, 90, 0), fc(100, 0, 60)}, 100, 0.3,
			&windowChoice{Start: 1, End: 2, Clean: false, Reclaim: 40, Size: 100}},
		{"equal R: the smaller window",
			[]fileCounters{fc(100, 50, 0), fc(50, 0, 0)}, 100, 0.5,
			&windowChoice{Start: 1, End: 2, Clean: false, Reclaim: 50, Size: 50}},
		{"the largest R wins over a better ratio",
			[]fileCounters{fc(100, 0, 0), fc(400, 100, 0)}, 1000, 0.5,
			&windowChoice{Start: 0, End: 2, Clean: true, Reclaim: 400, Size: 500}},
		{"a garbage-free file between two garbage files is rewritten to free both",
			[]fileCounters{fc(100, 0, 0), fc(100, 100, 0), fc(100, 0, 0)}, 300, 0.5,
			&windowChoice{Start: 0, End: 3, Clean: true, Reclaim: 200, Size: 300}},
		{"a garbage-free file is never at a window's edge",
			[]fileCounters{fc(100, 100, 0), fc(100, 0, 0), fc(100, 100, 0)}, 300, 0.5,
			&windowChoice{Start: 1, End: 2, Clean: true, Reclaim: 100, Size: 100}},
		{"no admissible window: every file is under the ratio",
			[]fileCounters{fc(100, 80, 0), fc(100, 90, 0)}, 1000, 0.5, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := selectWindow(tc.files, tc.maxBytes, tc.ratio)
			if tc.want == nil {
				assert.False(t, ok, "got %+v", got)
				return
			}
			require.True(t, ok)
			assert.Equal(t, *tc.want, got)
		})
	}
}

// garbageInMiddle writes three sealed segments, the middle one holding
// stale PUTs only, and leaves segment 4 active.
func garbageInMiddle(t *testing.T, e *Engine, h *history) {
	t.Helper()
	h.put(t, e, "a", "1") // seg 1: live
	forceRoll(t, e)
	for i := range 5 { // seg 2: k's older versions are garbage
		h.put(t, e, "k", strings.Repeat("v", 40+i))
	}
	forceRoll(t, e)
	h.put(t, e, "z", "1") // seg 3: live
	forceRoll(t, e)
}

// TestIncremental_StepMergesTheSelectedWindow (DD 2.5, 2.5.8): CompactStep
// merges only the window with garbage, without a roll; the other files are
// byte-for-byte unchanged and everything survives a reopen.
func TestIncremental_StepMergesTheSelectedWindow(t *testing.T) {
	sim := simfs.New()
	opts := testOptions(limits{})
	e := openTest(t, sim, opts)
	h := newHistory()
	garbageInMiddle(t, e, h)

	before := snapshot(t, sim, testDir)
	ran, err := e.CompactStep(context.Background())
	require.NoError(t, err)
	require.True(t, ran)
	out := compact(2, 2, 5)
	assert.Equal(t, []storage.FileName{seg(1), out, seg(3)}, e.store.SealedFiles())
	assert.Equal(t, uint32(4), activeID(t, e), "a step does not roll")
	assert.Equal(t, outsideWindow(before, seg(2)), outsideWindow(snapshot(t, sim, testDir), out))
	assert.Equal(t, uint64(1), e.Stats().Compactions)
	h.check(t, e)
	checkCounters(t, sim, testDir, e)

	ran, err = e.CompactStep(context.Background())
	require.NoError(t, err)
	assert.False(t, ran, "no garbage left: no admissible window")
	reopenBothWays(t, e, sim, opts, h)
}

// TestIncremental_StepWithoutWindowChangesNothing (DD 2.5.8): with no
// admissible window CompactStep returns false, touches no file and uses up
// no ID.
func TestIncremental_StepWithoutWindowChangesNothing(t *testing.T) {
	sim := simfs.New()
	e := openTest(t, sim, testOptions(limits{}))
	h := newHistory()
	h.put(t, e, "a", "1")
	forceRoll(t, e)
	h.put(t, e, "b", "1")
	forceRoll(t, e)

	before := snapshot(t, sim, testDir)
	mark := len(sim.Log())
	ran, err := e.CompactStep(context.Background())
	require.NoError(t, err)
	assert.False(t, ran)
	assert.Equal(t, mark, len(sim.Log()), "no file operation")
	assert.Equal(t, before, snapshot(t, sim, testDir))
	assert.Zero(t, e.Stats().Compactions)
	forceRoll(t, e)
	assert.Equal(t, uint32(4), activeID(t, e), "the step reserved no ID")
	h.check(t, e)
}

// TestIncremental_PutDuringStepWins (DD 2.5.5): a step does not roll, so a
// Put made during it lands in the active segment, whose ID is below the
// output's M. The exact-match swap leaves it alone, before and after a
// reopen.
func TestIncremental_PutDuringStepWins(t *testing.T) {
	sim := simfs.New()
	opts := testOptions(limits{})
	var e *Engine
	paused := false
	opts.afterCopy = func() {
		if !paused {
			paused = true
			require.NoError(t, e.Put([]byte("k"), []byte("during")))
		}
	}
	e = openTest(t, sim, opts)
	h := newHistory()
	garbageInMiddle(t, e, h)

	ran, err := e.CompactStep(context.Background())
	require.NoError(t, err)
	require.True(t, ran)
	h.live["k"] = "during"
	entry, ok := e.keydir.Get([]byte("k"))
	require.True(t, ok)
	assert.Equal(t, uint32(4), entry.FileID, "k points at the active segment, below M = 5")
	h.check(t, e)
	checkCounters(t, sim, testDir, e)
	checkLiveSum(t, e)
	opts.afterCopy = nil
	reopenBothWays(t, e, sim, opts, h)
}

// TestIncremental_SingleFlightAcrossModes (DD 2.5): one compaction of
// either kind runs at a time; the other kind gets ErrCompactionRunning.
func TestIncremental_SingleFlightAcrossModes(t *testing.T) {
	for _, stepFirst := range []bool{true, false} {
		name := map[bool]string{true: "Compact during a step", false: "step during Compact"}[stepFirst]
		t.Run(name, func(t *testing.T) {
			opts := testOptions(limits{})
			entered, release := pauseFirstCopy(&opts)
			sim := simfs.New()
			e := openTest(t, sim, opts)
			h := newHistory()
			garbageInMiddle(t, e, h)

			done := make(chan error, 1)
			go func() {
				if stepFirst {
					_, err := e.CompactStep(context.Background())
					done <- err
					return
				}
				done <- e.Compact(context.Background())
			}()
			<-entered
			if stepFirst {
				requireOnlyEngineError(t, e.Compact(context.Background()), ErrCompactionRunning)
			} else {
				_, err := e.CompactStep(context.Background())
				requireOnlyEngineError(t, err, ErrCompactionRunning)
			}
			close(release)
			require.NoError(t, <-done)
			assert.Equal(t, uint64(1), e.Stats().Compactions)
			h.check(t, e)
		})
	}
}

// TestIncremental_StepAfterClose: CompactStep on a closed engine is
// ErrClosed.
func TestIncremental_StepAfterClose(t *testing.T) {
	e, _ := openSim(t)
	require.NoError(t, e.Close())
	ran, err := e.CompactStep(context.Background())
	requireOnlyEngineError(t, err, ErrClosed)
	assert.False(t, ran)
}

// TestAutoCompact_RunsStepsWhileConditionHolds (DD 2.5, "Умова запуску"):
// one tick runs step after step while the thresholds hold and a window
// qualifies. With a budget of one segment each step is small, so it takes
// several. Stats.Compactions counts the steps and a later full merge.
func TestAutoCompact_RunsStepsWhileConditionHolds(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	h := buildCompactable(t, fsys, opts)
	ticker := newCompactTicker()
	ticker.install(&opts, 0.05, 1)
	opts.CompactMaxBytes = testSegmentSize
	e := openTest(t, fsys, opts)

	ticker.tick()
	steps := e.Stats().Compactions
	assert.GreaterOrEqual(t, steps, uint64(2), "several steps in one tick")
	if e.compactDue() {
		ran, err := e.CompactStep(context.Background())
		require.NoError(t, err)
		assert.False(t, ran, "the loop stopped only because no window qualified")
	}
	h.check(t, e)
	checkCounters(t, fsys, testDir, e)

	require.NoError(t, e.Compact(context.Background()))
	assert.Equal(t, steps+1, e.Stats().Compactions, "a full merge counts too")
	require.NoError(t, e.Close())
	opts.CompactInterval = 0
	h.check(t, reopen(t, fsys, fsys, testDir, opts))
}
