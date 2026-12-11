package engine

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Recovery by intervals (DD 2.4.2–2.4.7, DD 2.1 Storage item 8): a
// compaction output takes its window's place in replay order and
// supersedes the files inside its interval with lower IDs. Directories are
// hand-built, as an earlier run with incremental compaction would leave
// them. Names contain "Recover" for the group's verification filter.

// writeHint writes the hint of output data, which holds recs in order, as
// the compactor would (DD 2.2.2): one entry per record, tiling the file.
func writeHint(tb testing.TB, sim *simfs.SimFS, data storage.FileName, recs ...storage.Record) {
	tb.Helper()
	var (
		w   storage.HintWriter
		off int64
	)
	for _, r := range recs {
		require.NoError(tb, w.Add(storage.HintEntry{
			Key:         r.Key,
			Timestamp:   r.Timestamp,
			Type:        r.Type,
			ValueSize:   uint32(len(r.Value)),
			ValueOffset: storage.ValueOffset(off, len(r.Key)),
		}))
		off += storage.RecordSize(len(r.Key), uint32(len(r.Value)))
	}
	writeRaw(tb, sim, filepath.Join(testDir, data.WithKind(storage.KindHint).String()), w.Finish(data, off))
}

// middleWindow writes the files of a step merge of window [2, 3] into
// compact_2_3_9 between seg 1 and seg 4 (DD 3.3, scenario 2: a window in
// the middle of the log). Seg 1 holds a stale PUT of d, so the window has no
// clean predecessors and the output keeps d's tombstone (DD 2.5.2). Seg 4
// overwrites a after the window: replaying the output by its ID, after
// seg 4, would bring a2 back. keep lists which window files survive, as
// after a crash between the window's deletions (DD 2.5.6).
func middleWindow(tb testing.TB, sim *simfs.SimFS, keep ...uint32) storage.FileName {
	tb.Helper()
	window := map[uint32][]storage.Record{
		2: {putRec("a", "a2"), delRec("d")},
		3: {putRec("b", "b3")},
	}
	writeDataFile(tb, sim, testDir, seg(1).String(), true, putRec("a", "a1"), putRec("d", "d1"), putRec("x", "x1"))
	for _, id := range keep {
		writeDataFile(tb, sim, testDir, seg(id).String(), true, window[id]...)
	}
	out := compact(2, 3, 9)
	writeDataFile(tb, sim, testDir, out.String(), true, putRec("a", "a2"), delRec("d"), putRec("b", "b3"))
	writeDataFile(tb, sim, testDir, seg(4).String(), true, putRec("a", "a4"), putRec("x", "x4"))
	return out
}

// requireMiddleWindowState checks the state middleWindow describes, after
// the window's files are gone.
func requireMiddleWindowState(tb testing.TB, sim *simfs.SimFS, e *Engine) {
	tb.Helper()
	assertValue(tb, e, "a", "a4")
	assertValue(tb, e, "b", "b3")
	assertValue(tb, e, "x", "x4")
	_, err := e.Get([]byte("d"))
	require.ErrorIs(tb, err, ErrKeyNotFound, "the kept tombstone stops d1 from coming back")
	assert.Equal(tb, []string{
		lockFileName, compact(2, 3, 9).String(), seg(1).String(), seg(4).String(), seg(10).String(),
	}, listRecovered(tb, sim, testDir))
}

// TestRecover_MiddleWindowTakesItsPlace (DD 2.1 Storage item 8, DD 2.4.2,
// DD 2.4.3):
// the output is replayed between seg 1 and seg 4, by its interval, not
// after seg 4 by its ID; the new active segment is one above the output's
// ID (DD 2.4.7); files outside the window are untouched.
func TestRecover_MiddleWindowTakesItsPlace(t *testing.T) {
	sim := simfs.New()
	middleWindow(t, sim)
	outside := snapshot(t, sim, testDir)
	e := reopen(t, sim, sim, testDir, testOptions(limits{}))
	requireMiddleWindowState(t, sim, e)
	for _, base := range []string{seg(1).String(), seg(4).String()} {
		assert.Equal(t, outside[base], snapshot(t, sim, testDir)[base], "%s changed", base)
	}
}

// TestRecover_WindowLeftoversRemoved (DD 2.4.2, DD 2.5.6): a crash after
// any subset of the window's deletions leaves the rest; recovery removes
// every one of them, and the state is the same.
func TestRecover_WindowLeftoversRemoved(t *testing.T) {
	for _, keep := range [][]uint32{{2}, {3}, {2, 3}} {
		t.Run(fmt.Sprint(keep), func(t *testing.T) {
			sim := simfs.New()
			middleWindow(t, sim, keep...)
			e := reopen(t, sim, sim, testDir, testOptions(limits{}))
			requireMiddleWindowState(t, sim, e)
		})
	}
}

// TestRecover_IntervalRules has one row per planning rule of DD 2.4.2: which
// files survive, and which directories fail with ErrCorrupt before any
// change on disk.
func TestRecover_IntervalRules(t *testing.T) {
	type file struct {
		name storage.FileName
		recs []storage.Record
	}
	cases := []struct {
		name    string
		files   []file
		corrupt bool
		want    []storage.FileName // surviving data files, without the new active segment
		values  map[string]string
	}{
		{
			name: "equal intervals: the higher ID wins",
			files: []file{
				{seg(1), []storage.Record{putRec("a", "a1")}},
				{compact(2, 3, 9), []storage.Record{putRec("b", "old merge")}},
				{compact(2, 3, 12), []storage.Record{putRec("b", "b12")}},
			},
			want:   []storage.FileName{seg(1), compact(2, 3, 12)},
			values: map[string]string{"a": "a1", "b": "b12"},
		},
		{
			name: "an output contains an older output and segments",
			files: []file{
				{compact(1, 2, 5), []storage.Record{putRec("a", "a5")}},
				{seg(3), []storage.Record{putRec("a", "a3")}},
				{compact(1, 3, 7), []storage.Record{putRec("a", "a3")}},
				{seg(6), []storage.Record{putRec("c", "c6")}},
			},
			want:   []storage.FileName{compact(1, 3, 7), seg(6)},
			values: map[string]string{"a": "a3", "c": "c6"},
		},
		{
			name: "an output does not supersede a segment outside its interval",
			files: []file{
				{seg(1), []storage.Record{putRec("a", "a1")}},
				{compact(2, 2, 4), []storage.Record{putRec("b", "b2")}},
				{seg(3), []storage.Record{putRec("a", "a3")}},
			},
			want:   []storage.FileName{seg(1), compact(2, 2, 4), seg(3)},
			values: map[string]string{"a": "a3", "b": "b2"},
		},
		{
			name: "partial overlap",
			files: []file{
				{compact(1, 3, 7), []storage.Record{putRec("a", "1")}},
				{compact(3, 5, 8), []storage.Record{putRec("b", "2")}},
			},
			corrupt: true,
		},
		{
			name: "an output nested in an output with a lower ID",
			files: []file{
				{compact(1, 4, 7), []storage.Record{putRec("a", "1")}},
				{compact(2, 3, 9), []storage.Record{putRec("b", "2")}},
			},
			corrupt: true,
		},
		{
			// A segment inside an output's interval always has the lower ID
			// (lo <= hi < id), so only two outputs can overlap this way.
			name: "two outputs share one position",
			files: []file{
				{compact(2, 4, 5), []storage.Record{putRec("a", "1")}},
				{compact(4, 6, 7), []storage.Record{putRec("b", "2")}},
			},
			corrupt: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sim := simfs.New()
			for _, f := range c.files {
				writeDataFile(t, sim, testDir, f.name.String(), true, f.recs...)
			}
			if c.corrupt {
				before := snapshot(t, sim, testDir)
				_, err := Open(sim, testDir, testOptions(limits{}))
				require.ErrorIs(t, err, ErrCorrupt)
				assert.Contains(t, err.Error(), "overlap")
				requireLockFree(t, sim, testDir)
				assert.Equal(t, before, snapshot(t, sim, testDir), "nothing on disk changes before every file is classified")
				return
			}
			e := reopen(t, sim, sim, testDir, testOptions(limits{}))
			var got []storage.FileName
			for _, base := range dataFiles(t, sim, testDir) {
				name, _, err := storage.ParseFileName(base)
				require.NoError(t, err)
				if name.ID != activeID(t, e) {
					got = append(got, name)
				}
			}
			assert.ElementsMatch(t, c.want, got)
			for k, v := range c.values {
				assertValue(t, e, k, v)
			}
		})
	}
}

// TestRecover_TornTailByReplayPosition (DD 2.4.4, DD 2.1 Storage item 8):
// "last" means last in
// replay order. A torn tail in seg 4 is cut although the output's ID 9 is
// higher; a torn tail in seg 1, which an output follows, fails Open.
func TestRecover_TornTailByReplayPosition(t *testing.T) {
	t.Run("last segment after an output with a higher ID", func(t *testing.T) {
		sim := simfs.New()
		middleWindow(t, sim)
		good := fileSize(t, sim, testDir, seg(4).String())
		appendBytes(t, sim, testDir, seg(4).String(), damageByRule(t, "short payload").bytes)
		e := reopen(t, sim, sim, testDir, testOptions(limits{}))
		assert.Equal(t, good, fileSize(t, sim, testDir, seg(4).String()), "the torn tail is cut")
		requireMiddleWindowState(t, sim, e)
	})
	t.Run("segment followed by an output", func(t *testing.T) {
		sim := simfs.New()
		size := writeDataFile(t, sim, testDir, seg(1).String(), true, putRec("a", "a1"))
		appendBytes(t, sim, testDir, seg(1).String(), damageByRule(t, "short payload").bytes)
		writeDataFile(t, sim, testDir, compact(2, 3, 9).String(), true, putRec("b", "b3"))
		msg := requireOpenCorrupt(t, sim, seg(1).String(), size)
		assert.Contains(t, msg, "not the newest")
	})
}

// TestRecover_EveryOutputUsesItsOwnHint (DD 2.4.3, DD 2.4.6): with two
// surviving outputs, each is loaded from its own hint and neither data file
// is read at startup. The second hint holds a tombstone, which deletes a
// key the first output holds; KeyDir and the file counters equal a full
// recount (DD 2.5, DD 3.4 property 7).
func TestRecover_EveryOutputUsesItsOwnHint(t *testing.T) {
	sim := simfs.New()
	first, second := compact(1, 2, 7), compact(4, 5, 8)
	firstRecs := []storage.Record{putRec("a", "a7"), putRec("b", "b7")}
	secondRecs := []storage.Record{putRec("c", "c8"), delRec("a")}
	writeDataFile(t, sim, testDir, first.String(), true, firstRecs...)
	writeHint(t, sim, first, firstRecs...)
	writeDataFile(t, sim, testDir, seg(3).String(), true, putRec("b", "b3"))
	writeDataFile(t, sim, testDir, second.String(), true, secondRecs...)
	writeHint(t, sim, second, secondRecs...)
	writeDataFile(t, sim, testDir, seg(6).String(), true, putRec("d", "d6"))

	e, atOpen, _ := reopenCounting(t, sim, testOptions(limits{}))
	for _, out := range []storage.FileName{first, second} {
		assert.Positive(t, atOpen[out.WithKind(storage.KindHint).String()], "%s: the hint was read", out)
		assert.Zero(t, atOpen[out.String()], "%s: the data file was not read at startup", out)
	}
	_, err := e.Get([]byte("a"))
	require.ErrorIs(t, err, ErrKeyNotFound)
	assertValue(t, e, "b", "b3")
	assertValue(t, e, "c", "c8")
	assertValue(t, e, "d", "d6")
	tomb := storage.RecordSize(len("a"), 0)
	assert.Equal(t, tomb, e.files.snapshot()[second.ID].Tomb, "the hint's tombstone is counted")
}

// TestRecover_CountersFromScanAndHint (DD 2.4.3, DD 2.5): the counters an
// output's hint gives equal the ones a scan of it gives, tombstones
// included.
func TestRecover_CountersFromScanAndHint(t *testing.T) {
	build := func(tb testing.TB, withHint bool) map[uint32]fileCounters {
		sim := simfs.New()
		out := middleWindow(tb, sim)
		if withHint {
			writeHint(tb, sim, out, putRec("a", "a2"), delRec("d"), putRec("b", "b3"))
		}
		e, atOpen, _ := reopenCounting(tb, sim, testOptions(limits{}))
		assert.Equal(tb, withHint, atOpen[out.String()] == 0, "the hint was used: %v", withHint)
		return e.files.snapshot()
	}
	scanned, hinted := build(t, false), build(t, true)
	assert.Equal(t, scanned, hinted)
	out := scanned[9]
	assert.Equal(t, storage.RecordSize(1, 0), out.Tomb, "d's kept tombstone")
	assert.Equal(t, recordSize("b", "b3"), out.Live, "a2 is stale: seg 4 overwrote it")
}
