package engine

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/compactor"
	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Merges of a window (DD 2.5.1–2.5.7). The window is named by the test
// here; DD 2.5.8's selection is tested on its own. Names contain "Window"
// for the G6b verification command.

// forceRoll seals the active segment and starts the next one, so a test
// controls which records share a file.
func forceRoll(tb testing.TB, e *Engine) {
	tb.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	require.NoError(tb, e.rollLocked())
}

// compactWindow merges the sealed files ids, adjacent in replay order and
// given in that order, as a step would (mergeWindow), and requires success.
func compactWindow(tb testing.TB, e *Engine, ids ...uint32) compactor.Job {
	tb.Helper()
	job, err := mergeWindow(e, ids...)
	require.NoError(tb, err)
	return job
}

// mergeWindow merges the sealed files ids as a step would: no roll, the
// clean-predecessors flag from the counters, M from the engine's counter
// (ARCHITECTURE §5.5 step 1). It returns the merge's error, so crash tests
// can use it; a window that is not adjacent sealed files is a test bug and
// is reported as an error before anything changes.
func mergeWindow(e *Engine, ids ...uint32) (compactor.Job, error) {
	var job compactor.Job
	_, err := e.runCompaction(context.Background(), func() (compactor.Job, bool, error) {
		sealed := e.store.SealedFiles()
		start := slices.IndexFunc(sealed, func(f storage.FileName) bool { return len(ids) > 0 && f.ID == ids[0] })
		if start < 0 || start+len(ids) > len(sealed) {
			return compactor.Job{}, false, fmt.Errorf("test: window %v is not in the sealed files %v", ids, sealed)
		}
		window := sealed[start : start+len(ids)]
		for i, f := range window {
			if f.ID != ids[i] {
				return compactor.Job{}, false, fmt.Errorf("test: window %v is not adjacent in %v", ids, sealed)
			}
		}
		m, err := e.reserveIDLocked()
		if err != nil {
			return compactor.Job{}, false, err
		}
		job = e.windowJobLocked(window, e.cleanBeforeLocked(sealed, start), m)
		return job, true, nil
	})
	return job, err
}

// innerWindowIDs is the sealed files but the first and the last, in replay
// order: a window with older and newer files outside it.
func innerWindowIDs(tb testing.TB, e *Engine) []uint32 {
	tb.Helper()
	sealed := e.store.SealedFiles()
	require.GreaterOrEqual(tb, len(sealed), 3, "a middle window needs a file on each side")
	ids := make([]uint32, 0, len(sealed)-2)
	for _, f := range sealed[1 : len(sealed)-1] {
		ids = append(ids, f.ID)
	}
	return ids
}

// cleanBeforeLocked restates DD 2.5's clean predecessors independently of
// selectWindow: no sealed file before sealed[start] holds a stale PUT
// (Size − Live − Tomb = 0). e.mu must be held.
func (e *Engine) cleanBeforeLocked(sealed []storage.FileName, start int) bool {
	for _, f := range sealed[:start] {
		if c, ok := e.files[f.ID]; ok && c.Size-c.Live-c.Tomb != 0 {
			return false
		}
	}
	return true
}

// reopenBothWays closes e and reopens dir with its hints, then by scanning
// only, running every post-recovery check each time (reopen), and checks h.
func reopenBothWays(t *testing.T, e *Engine, sim *simfs.SimFS, opts Options, h *history) {
	t.Helper()
	require.NoError(t, e.Close())
	withHints := reopen(t, sim, sim, testDir, opts)
	h.check(t, withHints)
	require.NoError(t, withHints.Close())
	scanOpts := opts
	scanOpts.ignoreHints = true
	scanned := reopen(t, sim, sim, testDir, scanOpts)
	h.check(t, scanned)
	require.NoError(t, scanned.Close())
}

// outsideWindow returns the snapshot's files that are not in the window,
// not its hints and not the output.
func outsideWindow(snap map[string]string, window ...storage.FileName) map[string]string {
	out := make(map[string]string, len(snap))
	for name, data := range snap {
		out[name] = data
	}
	for _, f := range window {
		delete(out, f.String())
		delete(out, f.WithKind(storage.KindHint).String())
	}
	return out
}

// decodeAll decodes every record of a data file.
func decodeAll(tb testing.TB, data []byte) []checkerRecord {
	tb.Helper()
	var recs []checkerRecord
	for off := 0; off < len(data); {
		rec, ok := checkerDecode(data, off)
		require.True(tb, ok, "bad record at offset %d", off)
		recs = append(recs, rec)
		off += rec.size
	}
	return recs
}

// TestWindow_MiddleKeepsTombstones (DD 2.5.2): a middle window whose
// predecessor holds a stale PUT of a deleted key keeps that key's
// tombstone, with a hint entry of Type 2, and the key does not come back
// after a reopen with or without hints. The output's ID is above the
// active segment's and it takes its window's place; files outside the
// window are byte-for-byte unchanged, and a later full merge of files
// whose IDs are not in replay order still works.
func TestWindow_MiddleKeepsTombstones(t *testing.T) {
	sim := simfs.New()
	opts := testOptions(limits{})
	e := openTest(t, sim, opts)
	h := newHistory()
	h.put(t, e, "a", "1") // seg 1: a's PUT goes stale below
	h.put(t, e, "b", "1")
	forceRoll(t, e)
	h.del(t, e, "a") // seg 2: the window
	h.put(t, e, "c", "1")
	h.put(t, e, "c", "2")
	forceRoll(t, e)
	h.put(t, e, "d", "1") // seg 3
	forceRoll(t, e)       // seg 4 is active

	before := snapshot(t, sim, testDir)
	job := compactWindow(t, e, 2)
	require.False(t, job.CleanPredecessors, "seg 1 holds a's stale PUT")
	out := compact(2, 2, 5)
	require.Equal(t, out, job.OutputName(), "M = 5 is above the active segment 4")
	assert.Equal(t, []storage.FileName{seg(1), out, seg(3)}, e.store.SealedFiles())

	recs := decodeAll(t, readFile(t, sim, testDir+"/"+out.String()))
	require.Len(t, recs, 2)
	assert.Equal(t, storage.TypeDelete, recs[0].typ, "a's tombstone is kept")
	assert.Equal(t, "a", string(recs[0].key))
	assert.Equal(t, "c", string(recs[1].key), "only c's newest PUT")
	assert.Equal(t, outsideWindow(before, seg(2)), outsideWindow(snapshot(t, sim, testDir), out),
		"files outside the window are unchanged")
	checkCounters(t, sim, testDir, e)

	// A write after the step rolls to an ID above the output's.
	h.put(t, e, "e", "1")
	forceRoll(t, e)
	assert.Contains(t, dataFiles(t, sim, testDir), storage.SegmentName(6), "the next segment after M = 5 is 6")
	h.check(t, e)

	hint := trustedHint(t, sim, out)
	require.Len(t, hint, 2)
	assert.Equal(t, storage.TypeDelete, hint[0].Type, "the hint entry carries the tombstone's Type")
	assert.Equal(t, storage.TypePut, hint[1].Type)

	require.NoError(t, e.Compact(context.Background()))
	h.check(t, e)
	checkCounters(t, sim, testDir, e)
	reopenBothWays(t, e, sim, opts, h)
}

// TestWindow_CleanPredecessorsDropTombstones (DD 2.5.2): a middle window
// whose predecessors hold no stale PUT drops its tombstones, since every
// older PUT of the key is in the window and goes with them. The key stays
// deleted after a reopen.
func TestWindow_CleanPredecessorsDropTombstones(t *testing.T) {
	sim := simfs.New()
	opts := testOptions(limits{})
	e := openTest(t, sim, opts)
	h := newHistory()
	h.put(t, e, "b", "1") // seg 1: no stale PUT
	forceRoll(t, e)
	h.put(t, e, "a", "1") // seg 2: the window
	h.del(t, e, "a")
	h.put(t, e, "c", "1")
	forceRoll(t, e)
	h.put(t, e, "d", "1") // seg 3
	forceRoll(t, e)

	before := snapshot(t, sim, testDir)
	job := compactWindow(t, e, 2)
	require.True(t, job.CleanPredecessors)
	recs := decodeAll(t, readFile(t, sim, testDir+"/"+job.OutputName().String()))
	require.Len(t, recs, 1, "a's PUT and tombstone are both dropped")
	assert.Equal(t, "c", string(recs[0].key))
	assert.Equal(t, outsideWindow(before, seg(2)), outsideWindow(snapshot(t, sim, testDir), job.OutputName()))
	checkCounters(t, sim, testDir, e)
	reopenBothWays(t, e, sim, opts, h)
}

// TestWindow_EmptyOutputIsCommitted (DD 2.5.2): a window holding only
// garbage gives an empty output, which is still committed, because its
// name records that it supersedes the window.
func TestWindow_EmptyOutputIsCommitted(t *testing.T) {
	sim := simfs.New()
	opts := testOptions(limits{})
	e := openTest(t, sim, opts)
	h := newHistory()
	h.put(t, e, "b", "1")
	forceRoll(t, e)
	h.put(t, e, "x", "1") // seg 2: all garbage
	h.del(t, e, "x")
	forceRoll(t, e)

	job := compactWindow(t, e, 2)
	out := job.OutputName()
	assert.Zero(t, fileSize(t, sim, testDir, out.String()), "an empty output")
	assert.NotContains(t, dataFiles(t, sim, testDir), seg(2).String(), "the window is gone")
	assert.Contains(t, hintFiles(t, sim, testDir), out.WithKind(storage.KindHint).String())
	assert.Empty(t, trustedHint(t, sim, out))
	checkCounters(t, sim, testDir, e)
	reopenBothWays(t, e, sim, opts, h)
}

// TestWindow_SwapMovesCounters (DD 2.5.5, DD 2.5.8): after a step the output's
// counters hold its size, the swapped Live bytes and the kept tombstones,
// the window's counters are gone, and the sum of Live is liveBytes.
func TestWindow_SwapMovesCounters(t *testing.T) {
	sim := simfs.New()
	e := openTest(t, sim, testOptions(limits{}))
	h := newHistory()
	h.put(t, e, "a", "1")
	forceRoll(t, e)
	h.del(t, e, "a")
	h.put(t, e, "k", "v")
	forceRoll(t, e)
	h.put(t, e, "z", "1")
	forceRoll(t, e)

	job := compactWindow(t, e, 2, 3)
	e.mu.Lock()
	got := e.files.snapshot()
	e.mu.Unlock()
	assert.NotContains(t, got, uint32(2))
	assert.NotContains(t, got, uint32(3))
	assert.Equal(t, fileCounters{
		Size: recordSize("a", "") + recordSize("k", "v") + recordSize("z", "1"),
		Live: recordSize("k", "v") + recordSize("z", "1"),
		Tomb: recordSize("a", ""),
	}, got[job.Output])
	checkLiveSum(t, e)
	checkCounters(t, sim, testDir, e)
}

// trustedHint reads an output's hint through the trusted reader.
func trustedHint(tb testing.TB, sim *simfs.SimFS, out storage.FileName) []storage.HintEntry {
	tb.Helper()
	f, err := sim.Open(testDir + "/" + out.WithKind(storage.KindHint).String())
	require.NoError(tb, err)
	defer func() { require.NoError(tb, f.Close()) }()
	size := fileSize(tb, sim, testDir, out.String())
	var entries []storage.HintEntry
	require.NoError(tb, storage.ReadHint(f, out, size, func(e storage.HintEntry) error {
		e.Key = append([]byte(nil), e.Key...)
		entries = append(entries, e)
		return nil
	}))
	return entries
}
