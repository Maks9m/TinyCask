package engine

import (
	"bytes"
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

func TestReopen_RestoresLatestValuesAcrossSegments(t *testing.T) {
	fsys := simfs.New()
	e := openTest(t, fsys, testOptions(limits{}))
	h := newHistory()
	const keys = 40 // ~9 KiB of 200-byte values: at least three segments
	for i := range keys {
		h.put(t, e, numKey(i), strings.Repeat("v", 200)+numKey(i))
	}
	for i := 0; i < keys; i += 3 {
		h.put(t, e, numKey(i), "overwritten")
	}
	for i := 1; i < keys; i += 4 {
		h.del(t, e, numKey(i))
	}
	h.put(t, e, numKey(5), "deleted then put again")
	h.put(t, e, "empty", "")
	before := e.Stats()
	require.NoError(t, e.Close())
	require.GreaterOrEqual(t, len(dataFiles(t, fsys, testDir)), 3)

	e = reopen(t, fsys, fsys, testDir, testOptions(limits{}))
	h.check(t, e)
	after := e.Stats()
	assert.Equal(t, before.Keys, after.Keys)
	assert.Equal(t, before.LiveBytes, after.LiveBytes, "liveBytes must survive the restart")
	assert.Equal(t, before.DiskBytes, after.DiskBytes, "the new active segment is empty")
}

func TestReopen_RepeatedRestartsNeverAppendToOldFiles(t *testing.T) {
	fsys := simfs.New()
	h := newHistory()
	for round := range 4 {
		before := snapshot(t, fsys, testDir)
		wantActive := maxDataID(t, fsys, testDir) + 1

		e := reopen(t, fsys, fsys, testDir, testOptions(limits{}))
		h.check(t, e)
		id, size, ok := e.store.Active()
		require.True(t, ok)
		assert.Equal(t, wantActive, id, "round %d: active segment must be max+1", round)
		assert.Zero(t, size)

		for i := range 12 {
			h.put(t, e, fmt.Sprintf("r%d-%02d", round, i), strings.Repeat("x", 300))
		}
		if round > 0 {
			h.del(t, e, fmt.Sprintf("r%d-00", round-1))
			h.put(t, e, fmt.Sprintf("r%d-01", round-1), "updated")
		}
		require.NoError(t, e.Close())

		after := snapshot(t, fsys, testDir)
		for name, content := range before {
			assert.Equal(t, content, after[name], "round %d: %s from an earlier run changed", round, name)
		}
	}
}

func TestReopen_NewActiveSegmentIsMaxPlusOne(t *testing.T) {
	tests := []struct {
		name  string
		files []storage.FileName
		want  uint32
	}{
		{"empty directory", nil, firstSegmentID},
		{"single segment", []storage.FileName{seg(5)}, 6},
		{"gap in IDs", []storage.FileName{seg(2), seg(9)}, 10},
		{"leftover tmp keeps IDs growing", []storage.FileName{seg(3), tmp(1, 2, 7)}, 8},
		{"compaction output only", []storage.FileName{compact(1, 3, 4)}, 5},
		// DD 2.4.7: the output's ID is above the segment after its window.
		{"output ID above the last segment", []storage.FileName{compact(1, 4, 9), seg(5)}, 10},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fsys := simfs.New()
			require.NoError(t, fsys.MkdirAll(testDir))
			for _, f := range tc.files {
				writeDataFile(t, fsys, testDir, f.String(), false, putRec(f.String(), "v"))
			}
			e := reopen(t, fsys, fsys, testDir, testOptions(limits{}))
			id, _, ok := e.store.Active()
			require.True(t, ok)
			assert.Equal(t, tc.want, id)
			assert.Zero(t, fileSize(t, fsys, testDir, storage.SegmentName(tc.want)))
		})
	}
}

func TestRecover_FileIDsExhausted(t *testing.T) {
	fsys := simfs.New()
	name := storage.SegmentName(math.MaxUint32)
	writeDataFile(t, fsys, testDir, name, true)

	_, err := Open(fsys, testDir, testOptions(limits{}))
	require.Error(t, err)
	requireLockFree(t, fsys, testDir)
	assert.Equal(t, []string{lockFileName, name}, mustList(t, fsys, testDir))
}

func TestRecover_DeletesTmpFiles(t *testing.T) {
	fsys := simfs.New()
	writeDataFile(t, fsys, testDir, seg(1).String(), false, putRec("a", "1"))
	writeDataFile(t, fsys, testDir, tmp(1, 1, 2).String(), false, putRec("a", "from unfinished compaction"))
	appendBytes(t, fsys, testDir, tmp(1, 1, 2).String(), []byte("half a record"))
	writeDataFile(t, fsys, testDir, tmp(1, 4, 5).String(), false)

	e := reopen(t, fsys, fsys, testDir, testOptions(limits{}))
	assertValue(t, e, "a", "1")
	assert.Equal(t, []string{lockFileName, seg(1).String(), seg(6).String()}, listRecovered(t, fsys, testDir))
}

// TestRecover_SupersedeRule (DD 2.4.2): an output supersedes every file
// whose interval it contains, so neither old values nor deleted keys come
// back.
func TestRecover_SupersedeRule(t *testing.T) {
	fsys := simfs.New()
	// Hand-built: two full merges, the second containing the first, with
	// older and newer segments around them (DD 2.4.2).
	writeDataFile(t, fsys, testDir, seg(1).String(), true, putRec("a", "a1"), putRec("old", "o1"), putRec("resurrect", "r1"))
	writeDataFile(t, fsys, testDir, compact(1, 1, 2).String(), true, putRec("a", "a2"), putRec("old", "o2"))
	writeDataFile(t, fsys, testDir, seg(3).String(), true, putRec("a", "a3"))
	writeDataFile(t, fsys, testDir, seg(4).String(), true, delRec("resurrect"), putRec("b", "b4"))
	writeDataFile(t, fsys, testDir, compact(1, 4, 5).String(), true, putRec("a", "a5"), putRec("b", "b4"))
	writeDataFile(t, fsys, testDir, seg(6).String(), true, putRec("keep", "k6"), delRec("b"))
	// The newest segment was never synced, as after a crash: recovery must
	// sync it before Open returns (DD 2.4.5).
	writeDataFile(t, fsys, testDir, seg(7).String(), false, putRec("a", "a7"))

	e := reopen(t, fsys, fsys, testDir, testOptions(limits{}))
	assert.Equal(t, []string{
		lockFileName, compact(1, 4, 5).String(), seg(6).String(), seg(7).String(), seg(8).String(),
	}, listRecovered(t, fsys, testDir), "every file inside [1, 4] must be deleted")
	assertValue(t, e, "a", "a7")
	assertValue(t, e, "keep", "k6")
	for _, gone := range []string{"b", "old", "resurrect"} {
		_, err := e.Get([]byte(gone))
		assert.ErrorIs(t, err, ErrKeyNotFound, gone)
	}
	assert.Equal(t, 2, e.Stats().Keys)
}

func TestRecover_TornTailInHighestFileIsTruncated(t *testing.T) {
	for _, d := range damages(t) {
		t.Run(d.name, func(t *testing.T) {
			fsys := simfs.New()
			h, last, goodSize := buildMultiSegment(t, fsys, testDir)
			liveBefore := h.liveBytes()
			appendBytes(t, fsys, testDir, last, d.bytes)

			var logs bytes.Buffer
			opts := testOptions(limits{})
			opts.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			e := reopen(t, fsys, fsys, testDir, opts)

			h.check(t, e)
			assert.Equal(t, goodSize, fileSize(t, fsys, testDir, last), "tail must be cut to the last good record")
			synced, err := fsys.SyncedSize(filepath.Join(testDir, last))
			require.NoError(t, err)
			assert.Equal(t, goodSize, synced)
			assert.Equal(t, liveBefore, e.Stats().LiveBytes)
			_, err = e.Get([]byte("torn"))
			require.ErrorIs(t, err, ErrKeyNotFound)
			assert.Contains(t, logs.String(), "torn tail")
			assert.Contains(t, logs.String(), last)
			assert.Contains(t, logs.String(), fmt.Sprintf("dropped_bytes=%d", len(d.bytes)),
				"the warning reports how many bytes were cut")
		})
	}
}

// TestRecover_DamageInsideHighestFileFailsOpen is DD 3.3 scenario 5: damage
// in the middle of the newest segment, with an intact record after it, is not
// a torn tail (DD 2.4.4). Open fails with ErrCorrupt naming the file and the
// offset of c, and changes nothing. Cutting there would lose the
// acknowledged d.
func TestRecover_DamageInsideHighestFileFailsOpen(t *testing.T) {
	tests := []struct {
		name   string
		damage func(tb testing.TB, fsys vfs.FS, cOff int64)
	}{
		{"flipped value byte of c", func(tb testing.TB, fsys vfs.FS, cOff int64) {
			flipByte(tb, fsys, testDir, seg(2).String(), cOff+recordSize("c", "new")-1)
		}},
		{"flipped length field of c", func(tb testing.TB, fsys vfs.FS, cOff int64) {
			flipByte(tb, fsys, testDir, seg(2).String(), cOff+hdrValSizeOff+3)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fsys := simfs.New()
			writeDataFile(t, fsys, testDir, seg(1).String(), true, putRec("a", "old"), putRec("c", "old"))
			writeDataFile(t, fsys, testDir, seg(2).String(), true,
				putRec("a", "new"), putRec("b", "b"), putRec("c", "new"), putRec("d", "d"))
			cOff := recordSize("a", "new") + recordSize("b", "b")
			tc.damage(t, fsys, cOff)

			requireOpenCorrupt(t, fsys, seg(2).String(), cOff)
		})
	}
}

// TestRecover_TornTailInCompactFileFailsOpen: a torn tail is cut only in a seg_
// file. A compact_ file was synced before its rename, so a torn tail there is
// damage (DD 2.4.4).
func TestRecover_TornTailInCompactFileFailsOpen(t *testing.T) {
	fsys := simfs.New()
	size := writeDataFile(t, fsys, testDir, compact(1, 2, 3).String(), true, putRec("a", "1"))
	appendBytes(t, fsys, testDir, compact(1, 2, 3).String(), damageByRule(t, "short payload").bytes)

	msg := requireOpenCorrupt(t, fsys, compact(1, 2, 3).String(), size)
	assert.Contains(t, msg, "torn tail in a compact file")
}

func TestRecover_MalformedFileNameFailsOpen(t *testing.T) {
	fsys := simfs.New()
	writeDataFile(t, fsys, testDir, seg(1).String(), true, putRec("a", "1"))
	writeDataFile(t, fsys, testDir, "seg_12.data", true, putRec("b", "2"))
	before := snapshot(t, fsys, testDir)

	_, err := Open(fsys, testDir, testOptions(limits{}))
	require.ErrorIs(t, err, ErrCorrupt, "DD 2.1: a malformed data-file name means the directory can't be trusted")
	require.ErrorIs(t, err, storage.ErrBadFileName)
	assert.Contains(t, err.Error(), "seg_12.data")
	requireLockFree(t, fsys, testDir)
	assert.Equal(t, before, snapshot(t, fsys, testDir))
}

// TestOpen_SyncsParentOfCreatedDirectory (DD 2.4.1, DD 2.7.2): an Open that
// creates the data directory syncs the parent of each directory it created.
func TestOpen_SyncsParentOfCreatedDirectory(t *testing.T) {
	rec := &syncDirRecorder{FS: simfs.New()}
	e, err := Open(rec, testDir, testOptions(limits{}))
	require.NoError(t, err)
	require.NoError(t, e.Close())
	assert.Equal(t, []string{"/db", "/", testDir}, rec.synced,
		"parents of /db/data and /db first, then the data directory for the new segment")
}

// DD 2.4.1, DD 2.7.2: an Open of an existing data directory syncs the
// parents too, since an earlier Open may have created them unsynced.
func TestOpen_SyncsParentOfExistingDirectory(t *testing.T) {
	fsys := simfs.New()
	e, err := Open(fsys, testDir, testOptions(limits{}))
	require.NoError(t, err)
	require.NoError(t, e.Close())

	rec := &syncDirRecorder{FS: fsys}
	e, err = Open(rec, testDir, testOptions(limits{}))
	require.NoError(t, err)
	require.NoError(t, e.Close())
	assert.Equal(t, []string{"/db", "/", testDir}, rec.synced)
}

// TestCrash_DirectoryCreatedByFailedOpenIsSynced (DD 2.7.2, found by DD 3.4
// property 1): an Open that creates the data directory and fails before
// syncing its parent leaves the directory unsynced. The next Open must sync
// it, or a power loss erases the directory with every acknowledged write.
func TestCrash_DirectoryCreatedByFailedOpenIsSynced(t *testing.T) {
	for nth := 1; nth <= openParentSyncs; nth++ {
		t.Run(fmt.Sprintf("parent sync %d fails", nth), func(t *testing.T) {
			fsys := simfs.New()
			fsys.FailNth(simfs.OpSyncDir, nth, nil)
			_, err := Open(fsys, testDir, testOptions(limits{}))
			require.ErrorIs(t, err, simfs.ErrInjected)

			opts := testOptions(limits{}, withSync(SyncAlways))
			e, err := Open(fsys, testDir, opts)
			require.NoError(t, err)
			require.NoError(t, e.Put([]byte("k"), []byte("v")))
			fsys.Crash()
			require.Error(t, e.Close())
			fsys.Restart(simfs.LoseUnsynced)

			assertValue(t, reopen(t, fsys, fsys, testDir, testOptions(limits{})), "k", "v")
		})
	}
}

// syncDirRecorder records SyncDir calls in order. Not safe for concurrent use.
type syncDirRecorder struct {
	vfs.FS
	synced []string
}

func (r *syncDirRecorder) SyncDir(dir string) error {
	r.synced = append(r.synced, dir)
	return r.FS.SyncDir(dir)
}

// requireOpenCorrupt asserts that Open fails with ErrCorrupt for file at
// offset, through a *storage.ScanError, leaving the directory unchanged and
// LOCK free. It returns the error message.
func requireOpenCorrupt(tb testing.TB, fsys vfs.FS, file string, offset int64) string {
	tb.Helper()
	before := snapshot(tb, fsys, testDir)

	_, err := Open(fsys, testDir, testOptions(limits{}))
	require.ErrorIs(tb, err, ErrCorrupt)
	require.ErrorIs(tb, err, storage.ErrCorrupt)
	var se *storage.ScanError
	require.ErrorAs(tb, err, &se)
	assert.Equal(tb, offset, se.Offset)
	assert.Contains(tb, err.Error(), file, "the error must name the file")
	assert.Contains(tb, err.Error(), fmt.Sprintf("offset %d", offset), "the error must name the offset")

	requireLockFree(tb, fsys, testDir)
	assert.Equal(tb, before, snapshot(tb, fsys, testDir), "a failed Open must leave the directory untouched")
	return err.Error()
}

// TestCrash_RestartThenPowerLoss is DD 3.3 scenario 4 in full, a chained
// failure: under sync=interval a Put is acknowledged, the process crashes
// before any tick, the engine restarts and serves the key, runs a few ticks,
// closes cleanly, and then the power fails. The key must survive both loss
// modes: recovery fsyncs the replayed file before taking writes (DD 2.4.5,
// DD 2.7.2), or the power loss would drop it.
func TestCrash_RestartThenPowerLoss(t *testing.T) {
	losses := []struct {
		name string
		mode func(tb testing.TB) simfs.RestartMode
	}{
		{"lose every unsynced byte", func(testing.TB) simfs.RestartMode { return simfs.LoseUnsynced }},
		{"keep a random unsynced prefix", func(tb testing.TB) simfs.RestartMode {
			return simfs.KeepUnsyncedPrefix(testRand(tb))
		}},
	}
	for _, loss := range losses {
		t.Run(loss.name, func(t *testing.T) {
			fsys := simfs.New()
			opts := testOptions(limits{}, withSync(SyncInterval)) // a ticker that never fires
			e, err := Open(fsys, testDir, opts)
			require.NoError(t, err)
			h := newHistory()
			h.put(t, e, "k", "acknowledged")
			h.put(t, e, "j", "also acknowledged")
			h.del(t, e, "j")

			fsys.Crash() // process crash before any tick: seg_1 was never synced
			fsys.Restart(simfs.KeepAll)
			require.Error(t, e.Close(), "every handle died in the crash")

			tk := newManualTicker()
			afterCrash := testOptions(limits{})
			tk.install(&afterCrash)
			e = reopen(t, fsys, fsys, testDir, afterCrash)
			h.check(t, e)
			h.put(t, e, "after", "restart")
			tk.tick()
			tk.tick()
			require.NoError(t, e.Close())

			fsys.Restart(loss.mode(t))
			h.check(t, reopen(t, fsys, fsys, testDir, opts))
		})
	}
}

// TestRecover_CorruptLowerFileFailsOpen: a torn tail is allowed only in the
// newest file (DD 2.4.4), so any early stop in an older one fails Open.
func TestRecover_CorruptLowerFileFailsOpen(t *testing.T) {
	type corruptCase struct {
		name string
		// rule is the violation the error must name ("" to skip the check).
		rule string
		// build fills testDir and returns the damaged file and bad offset.
		build func(tb testing.TB, fsys vfs.FS) (file string, offset int64)
	}
	threeFiles := func(tb testing.TB, fsys vfs.FS) int64 {
		size := writeDataFile(tb, fsys, testDir, seg(1).String(), true, putRec("a", "aaaa"), putRec("b", "bbbb"))
		writeDataFile(tb, fsys, testDir, seg(2).String(), true, putRec("c", "cccc"))
		writeDataFile(tb, fsys, testDir, tmp(1, 2, 3).String(), false, putRec("x", "unfinished"))
		return size
	}
	var tests []corruptCase
	for _, d := range damages(t) {
		tests = append(tests, corruptCase{"tail of seg_1: " + d.name, d.rule, func(tb testing.TB, fsys vfs.FS) (string, int64) {
			size := threeFiles(tb, fsys)
			appendBytes(tb, fsys, testDir, seg(1).String(), d.bytes)
			return seg(1).String(), size
		}})
	}
	tests = append(tests,
		corruptCase{"first record of seg_1", "checksum mismatch", func(tb testing.TB, fsys vfs.FS) (string, int64) {
			threeFiles(tb, fsys)
			flipByte(tb, fsys, testDir, seg(1).String(), recordSize("a", "aaaa")-1)
			return seg(1).String(), 0
		}},
		corruptCase{"torn tail behind an empty newer segment", "", func(tb testing.TB, fsys vfs.FS) (string, int64) {
			size := writeDataFile(tb, fsys, testDir, seg(1).String(), true, putRec("a", "aaaa"))
			appendBytes(tb, fsys, testDir, seg(1).String(), []byte("torn"))
			writeDataFile(tb, fsys, testDir, seg(2).String(), true)
			return seg(1).String(), size
		}},
	)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fsys := simfs.New()
			file, wantOff := tc.build(t, fsys)
			msg := requireOpenCorrupt(t, fsys, file, wantOff)
			assert.Contains(t, msg, tc.rule, "the error must name the broken rule")
		})
	}
}

func TestRecover_DuplicateFileIDFailsOpen(t *testing.T) {
	fsys := simfs.New()
	writeDataFile(t, fsys, testDir, seg(3).String(), true, putRec("a", "1"))
	// [1, 2] does not hold [3, 3], so both survive with the same ID.
	writeDataFile(t, fsys, testDir, compact(1, 2, 3).String(), true, putRec("a", "2"))
	before := snapshot(t, fsys, testDir)

	_, err := Open(fsys, testDir, testOptions(limits{}))
	require.ErrorIs(t, err, ErrCorrupt)
	requireLockFree(t, fsys, testDir)
	assert.Equal(t, before, snapshot(t, fsys, testDir))
}

func TestRecover_FaultsFailOpenHarmlessly(t *testing.T) {
	tests := []struct {
		name string
		op   simfs.Op
		// untouched: the fault hits while scanning, before any change.
		untouched bool
	}{
		{"open during scan", simfs.OpOpen, true},
		{"read during scan", simfs.OpReadAt, true},
		{"remove tmp", simfs.OpRemove, false},
		{"sync directory after remove", simfs.OpSyncDir, false},
		{"truncate torn tail", simfs.OpTruncate, false},
		{"sync repaired tail", simfs.OpSync, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fsys := simfs.New()
			h, last, goodSize := buildMultiSegment(t, fsys, testDir)
			appendBytes(t, fsys, testDir, last, []byte("torn tail bytes"))
			writeDataFile(t, fsys, testDir, tmp(1, 2, 99).String(), false, putRec("x", "unfinished"))
			before := snapshot(t, fsys, testDir)

			fsys.FailNth(tc.op, 1, nil)
			_, err := Open(fsys, testDir, testOptions(limits{}))
			requireTranslatedIO(t, err, simfs.ErrInjected) // DD 2.3.3.4
			requireLockFree(t, fsys, testDir)
			if tc.untouched {
				assert.Equal(t, before, snapshot(t, fsys, testDir))
			}

			// The fault fired once; a clean restart recovers everything.
			e := reopen(t, fsys, fsys, testDir, testOptions(limits{}))
			h.check(t, e)
			assert.Equal(t, goodSize, fileSize(t, fsys, testDir, last))
			assert.NotContains(t, mustList(t, fsys, testDir), tmp(1, 2, 99).String())
		})
	}
}

// TestFault_RecoverClassifyReadFails: DD 2.4.4 says a stop is classified by
// the bytes, so a read error while classifying is no verdict. The scan reads
// each file once (files are far below the scan chunk); the next ReadAt is the
// classifier's search past the torn tail in the newest segment. Open must
// fail with the I/O error in the chain (as ErrIO, the catch-all of
// DD 2.3.3.4), change nothing, and the next Open must still cut the tail
// (DD 2.4.5): the failed read was no verdict on the bytes.
func TestFault_RecoverClassifyReadFails(t *testing.T) {
	fsys := simfs.New()
	h, last, goodSize := buildMultiSegment(t, fsys, testDir)
	// Longer than a header, or the classifier has nothing to read.
	appendBytes(t, fsys, testDir, last, []byte(strings.Repeat("t", 3*storage.HeaderSize)))
	before := snapshot(t, fsys, testDir)

	// Let one scan read per file through; the next read is the classifier's.
	fsys.FailNth(simfs.OpReadAt, len(dataFiles(t, fsys, testDir))+1, nil)
	_, err := Open(fsys, testDir, testOptions(limits{}))
	requireTranslatedIO(t, err, simfs.ErrInjected)
	requireLockFree(t, fsys, testDir)
	assert.Equal(t, before, snapshot(t, fsys, testDir), "nothing changes before every file is classified")

	e := reopen(t, fsys, fsys, testDir, testOptions(limits{}))
	h.check(t, e)
	assert.Equal(t, goodSize, fileSize(t, fsys, testDir, last), "the torn tail is cut by the next Open")
}

// TestReopen_LoweredLimits is DD 3.3 scenario 6, first half: data written
// under the default limits, reopened with a 1000-byte value limit and a
// 16-byte key limit. Limits are write policy (DD 2.8.2): nothing already on
// disk is dropped or refused, and only new Puts see the new limits.
func TestReopen_LoweredLimits(t *testing.T) {
	fsys := simfs.New()
	e := reopen(t, fsys, fsys, testDir, testOptions(limits{}))
	h := newHistory()
	longKey := strings.Repeat("k", 100)
	for _, n := range []int{999, 1000, 1001, 2000} {
		h.put(t, e, fmt.Sprintf("value-%d", n), strings.Repeat("v", n))
	}
	h.put(t, e, longKey, "a key over the new limit")
	for i := range 5 {
		h.put(t, e, numKey(i), "small record after the large ones")
	}
	require.NoError(t, e.Close())

	lowered := limits{key: 16, value: 1000}
	e = reopen(t, fsys, fsys, testDir, testOptions(lowered))
	h.check(t, e)

	require.ErrorIs(t, e.Put([]byte("new"), []byte(strings.Repeat("v", 1001))), ErrValueTooLarge)
	require.ErrorIs(t, e.Put([]byte(longKey), []byte("v")), ErrKeyTooLarge)
	h.put(t, e, "new", strings.Repeat("v", 1000))
	h.del(t, e, "value-2000")
	h.del(t, e, longKey)
	h.check(t, e)
	require.NoError(t, e.Close())

	h.check(t, reopen(t, fsys, fsys, testDir, testOptions(lowered)))
}

// TestReopen_RaisedLimits is DD 3.3 scenario 6, second half (DD 2.2.1,
// DD 2.8.2): a 1.5 MiB value
// written under a 2 MiB limit stays readable after a reopen with the default
// 1 MiB limit, which then refuses new values above 1 MiB.
func TestReopen_RaisedLimits(t *testing.T) {
	const big = 3 << 19 // 1.5 MiB
	fsys := simfs.New()
	e := reopen(t, fsys, fsys, testDir, testOptions(limits{value: 2 << 20}))
	h := newHistory()
	h.put(t, e, "under-default", strings.Repeat("u", 1<<20))
	h.put(t, e, "big", strings.Repeat("b", big))
	for i := range 5 {
		h.put(t, e, numKey(i), "small record after the big one")
	}
	require.NoError(t, e.Close())

	e = reopen(t, fsys, fsys, testDir, testOptions(limits{}))
	h.check(t, e)

	require.ErrorIs(t, e.Put([]byte("big2"), []byte(strings.Repeat("b", big))), ErrValueTooLarge)
	require.ErrorIs(t, e.Put([]byte("big2"), []byte(strings.Repeat("b", 1<<20+1))), ErrValueTooLarge)
	h.put(t, e, "at-default", strings.Repeat("a", 1<<20))
	h.del(t, e, "big")
	h.check(t, e)
	require.NoError(t, e.Close())

	h.check(t, reopen(t, fsys, fsys, testDir, testOptions(limits{})))
}

func TestReopen_OnOSFS(t *testing.T) {
	fsys := vfs.OSFS{}
	dir := filepath.Join(t.TempDir(), "data")
	h, last, goodSize := buildMultiSegment(t, fsys, dir)
	appendBytes(t, fsys, dir, last, damageByRule(t, "checksum mismatch").bytes)
	writeDataFile(t, fsys, dir, tmp(1, 2, 99).String(), false)

	e := reopen(t, fsys, nil, dir, testOptions(limits{}))
	h.check(t, e)
	assert.Equal(t, goodSize, fileSize(t, fsys, dir, last))
	require.NoError(t, e.Put([]byte("after"), []byte("restart")))
	require.NoError(t, e.Close())

	e = reopen(t, fsys, nil, dir, testOptions(limits{}))
	h.put(t, e, "after", "restart")
	h.check(t, e)
}
