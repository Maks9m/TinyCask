package engine

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Failure paths of one CompactStep (DD 2.5.7, DD 2.7.3, DD 2.3.3). The
// full merge's fault points are in TestFault_Compact; a step differs by
// having no roll, a window output above the active segment, and counters
// moved by transferCountersLocked. Call numbers count from CompactStep on
// garbageInMiddle's files: tmp create 1; active segment sync 1 (DD 2.5.3);
// output sync 2, close 1, rename 1, syncdir 1; hint create 2, sync 3,
// syncdir 2; register sync 4; drop remove 1 and syncdir 3.

// TestCrash_StepSyncsNewerRecordsBeforeCommit (DD 2.5.3, DD 2.7.1; found by
// DD 3.4 property 1): a step drops an old PUT whose key KeyDir points at a
// newer record, and an old PUT of a key deleted since. Those newer records
// may lie unsynced in the active segment, which a step does not roll, so
// the merge fsyncs the active segment before its commit. Otherwise a power
// loss after the step loses the newer records while the commit has already
// made the old ones unreachable: a state that never existed. A full merge
// sets the same flag, for writes that land during its copy.
func TestCrash_StepSyncsNewerRecordsBeforeCommit(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{}, withSync(SyncInterval)) // a silent ticker: no interval fsync
	e, err := Open(fsys, testDir, opts)
	require.NoError(t, err)
	require.NoError(t, e.Put([]byte("k"), []byte("old")))
	require.NoError(t, e.Put([]byte("d"), []byte("doomed")))
	forceRoll(t, e) // the old records are sealed, so synced
	require.NoError(t, e.Put([]byte("k"), []byte("new")))
	require.NoError(t, e.Delete([]byte("d")))

	ran, err := e.CompactStep(context.Background())
	require.NoError(t, err)
	require.True(t, ran, "the sealed file is all garbage, so it is a window")
	fsys.Crash()
	require.Error(t, e.Close())
	fsys.Restart(simfs.LoseUnsynced)

	e = reopen(t, fsys, fsys, testDir, opts)
	assertValue(t, e, "k", "new")
	_, err = e.Get([]byte("d"))
	assert.ErrorIs(t, err, ErrKeyNotFound)
}

func noTmp(t *testing.T, sim *simfs.SimFS) {
	t.Helper()
	for _, name := range mustList(t, sim, testDir) {
		assert.False(t, strings.HasSuffix(name, ".tmp"), "left %s", name)
	}
}

// checkServedCounters recounts the counters of the files the Store serves
// (sealed files in replay order, then the active segment) and compares them
// with the engine's (DD 2.5). Unlike checkCounters it tolerates superseded
// inputs still on disk after a failed drop, which only a reopen removes
// (DD 2.4.2); counters of files that are no longer served must be zero.
func checkServedCounters(t *testing.T, sim *simfs.SimFS, e *Engine) {
	t.Helper()
	active, ok, err := storage.ParseFileName(fileNameByID(t, sim, testDir, activeID(t, e)))
	require.NoError(t, err)
	require.True(t, ok)
	served := append(append([]storage.FileName{}, e.store.SealedFiles()...), active)
	want := make(map[uint32]fileCounters)
	last := make(map[string]logRecord)
	for _, name := range served {
		data := readFile(t, sim, filepath.Join(testDir, name.String()))
		c := fileCounters{Size: int64(len(data))}
		for off := 0; off < len(data); {
			rec, ok := checkerDecode(data, off)
			require.True(t, ok, "%s: bad record at offset %d", name, off)
			if rec.typ == storage.TypeDelete {
				c.Tomb += int64(rec.size)
			}
			last[string(rec.key)] = logRecord{typ: rec.typ, fileID: name.ID, valueSize: rec.valueSize}
			off += rec.size
		}
		want[name.ID] = c
	}
	for key, rec := range last {
		if rec.typ == storage.TypePut {
			c := want[rec.fileID]
			c.Live += storage.RecordSize(len(key), rec.valueSize)
			want[rec.fileID] = c
		}
	}
	got := e.files.snapshot()
	for id, c := range got {
		if _, ok := want[id]; !ok {
			assert.Zero(t, c, "counters of file %d, which is not served", id)
		}
	}
	for id, c := range want {
		assert.Equal(t, c, got[id], "counters of file %d", id)
	}
}

// TestFault_IncrementalNoSpace (DD 2.5.7, DD 2.3.3.3): a full disk during a
// step's copy gives ErrNoSpace, removes the .tmp, leaves every file
// byte-identical, the engine writable and the counters equal to a recount;
// the step then succeeds once there is room.
func TestFault_IncrementalNoSpace(t *testing.T) {
	sim := simfs.New()
	opts := testOptions(limits{})
	e := openTest(t, sim, opts)
	h := newHistory()
	garbageInMiddle(t, e, h)

	before := snapshot(t, sim, testDir)
	sim.SetQuota(totalFileSize(t, sim, testDir) + 20) // not enough for the copy
	ran, err := e.CompactStep(context.Background())
	assert.True(t, ran)
	requireOnlyEngineError(t, err, ErrNoSpace)
	assert.False(t, e.Stats().ReadOnly)
	noTmp(t, sim)
	assert.Equal(t, before, snapshot(t, sim, testDir))
	h.check(t, e)
	checkCounters(t, sim, testDir, e)

	sim.SetQuota(simfs.NoQuota)
	h.put(t, e, "after", "nospace")
	ran, err = e.CompactStep(context.Background())
	require.NoError(t, err)
	assert.True(t, ran, "the step can be retried")
	h.check(t, e)
	checkCounters(t, sim, testDir, e)
	reopenBothWays(t, e, sim, opts, h)
}

// TestFault_IncrementalFailures (DD 2.5.7, DD 2.7.3): a failed write of the
// copy leaves the files untouched and the engine writable; a failed fsync of
// the active segment before the commit, of the output, of the directory
// after the rename, of the registered output,
// or of the directory after the drop makes the engine read-only; a failed
// remove of an input after the swap leaves it writable. In every case the
// counters equal a recount of the files the Store serves (including after a
// failure past Register), every key reads back, and a reopen holds the model.
func TestFault_IncrementalFailures(t *testing.T) {
	// Each call is found in the log of a dry run of the same step. A step
	// does not roll, so the active segment it syncs before the commit
	// (DD 2.5.3) is the one open before it.
	dry := simfs.New()
	dryEngine := openTest(t, dry, testOptions(limits{}))
	garbageInMiddle(t, dryEngine, newHistory())
	active := storage.SegmentName(activeID(t, dryEngine))
	ops := loggedBy(dry, func() {
		_, err := dryEngine.CompactStep(context.Background())
		require.NoError(t, err)
	})
	tmp := logEntryField(t, ops, "create compact_", 1) // the output's .tmp comes first
	data := logEntryField(t, ops, "rename "+tmp, 2)
	rename := "rename " + tmp + " " + data
	dir := filepath.Base(testDir)

	cases := []struct {
		name     string
		call     call
		want     error
		readOnly bool
		same     bool // no file changed
	}{
		{"write copy", call{entry: "write " + tmp}, ErrIO, false, true},
		{"create tmp", call{entry: "create " + tmp}, ErrIO, false, true},
		{"sync active segment", call{entry: "sync " + active}, ErrReadOnly, true, true},
		{"sync output", call{entry: "sync " + tmp}, ErrReadOnly, true, false},
		{"syncdir after rename", call{entry: "syncdir " + dir, after: rename}, ErrReadOnly, true, false},
		{"register sync", call{entry: "sync " + data}, ErrReadOnly, true, false},
		{"remove input", call{entry: "remove *"}, ErrIO, false, false},
		{"syncdir after drop", call{entry: "syncdir " + dir, last: true}, ErrReadOnly, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			op, n := ordinal(t, ops, c.call)
			t.Logf("fails %s call %d", op, n)
			sim := simfs.New()
			opts := testOptions(limits{})
			e, err := Open(sim, testDir, opts)
			require.NoError(t, err)
			h := newHistory()
			garbageInMiddle(t, e, h)
			before := snapshot(t, sim, testDir)

			sim.FailNth(op, n, nil)
			ran, err := e.CompactStep(context.Background())
			assert.True(t, ran)
			assert.False(t, sim.Disarm(op), "the fault fired")
			requireTranslatedIO(t, err, simfs.ErrInjected)
			requireOnlyEngineError(t, err, c.want)
			assert.Equal(t, c.readOnly, e.Stats().ReadOnly)
			noTmp(t, sim)
			if c.same {
				assert.Equal(t, before, snapshot(t, sim, testDir))
			}
			h.check(t, e)
			checkServedCounters(t, sim, e)
			if c.readOnly {
				require.ErrorIs(t, e.Put([]byte("x"), []byte("y")), ErrReadOnly)
			} else {
				h.put(t, e, "after", "fault")
				_, err = e.CompactStep(context.Background())
				require.NoError(t, err, "a later step can run")
				h.check(t, e)
				checkServedCounters(t, sim, e)
			}
			reopenBothWays(t, e, sim, opts, h)
		})
	}
}
