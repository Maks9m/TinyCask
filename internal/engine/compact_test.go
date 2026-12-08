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
	"github.com/Maks9m/TinyCask/internal/vfs"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Compaction (DD 2.5, ARCHITECTURE §5.5): the merge itself, its step order
// and its failures. Concurrency, cancellation and crashes are in the other
// compact_*_test.go files.

const compactKeys = 30

func compactValue(round int) string { return fmt.Sprintf("r%d-", round) + strings.Repeat("v", 190) }

// buildCompactable writes several segments full of garbage through an
// engine and closes it, so every byte is synced: 30 keys, keys 0-9
// rewritten, keys 20-24 deleted (their PUTs and tombstones are in different
// files, the resurrection case of DD 2.5).
func buildCompactable(tb testing.TB, fsys vfs.FS, opts Options) *history {
	tb.Helper()
	e, err := Open(fsys, testDir, opts)
	require.NoError(tb, err)
	h := newHistory()
	for i := range compactKeys {
		h.put(tb, e, numKey(i), compactValue(0))
	}
	for i := range 10 {
		h.put(tb, e, numKey(i), compactValue(1))
	}
	for i := 20; i < 25; i++ {
		h.del(tb, e, numKey(i))
	}
	require.NoError(tb, e.Close())
	require.GreaterOrEqual(tb, len(dataFiles(tb, fsys, testDir)), 3, "the fixture spans several segments")
	return h
}

// requireCompactedLayout checks the directory holds exactly compact_<m>.data
// and the newer segments (DD 2.5.6), with no .tmp left, and that the only
// hint is compact_<m>.hint (DD 2.5.4): older hints went with their files.
func requireCompactedLayout(tb testing.TB, fsys vfs.FS, m uint32, newer ...uint32) {
	tb.Helper()
	want := []string{mergedName(m)}
	for _, id := range newer {
		want = append(want, storage.SegmentName(id))
	}
	require.Equal(tb, want, dataFiles(tb, fsys, testDir))
	require.Equal(tb, []string{mergedHintName(m)}, hintFiles(tb, fsys, testDir))
	require.NotContains(tb, mustList(tb, fsys, testDir), mergedHintTmpName(m))
}

// TestCompact_MergesEverySealedFile (DD 2.5.1-2.5.6): after a merge the
// directory holds compact_1_<M-1>_<M>.data and the new active segment M+1, disk use
// drops to the live bytes, every key reads back and deleted keys stay
// deleted, before and after reopen.
func TestCompact_MergesEverySealedFile(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	h := buildCompactable(t, fsys, opts)
	e := openTest(t, fsys, opts)
	active := activeID(t, e)
	diskBefore := totalFileSize(t, fsys, testDir)

	require.NoError(t, e.Compact(context.Background()))

	m := active + 1
	requireCompactedLayout(t, fsys, m, m+1)
	assert.Equal(t, m+1, activeID(t, e), "the new active segment is M+1")
	diskAfter := totalFileSize(t, fsys, testDir)
	assert.Less(t, diskAfter, diskBefore)
	assert.Equal(t, h.liveBytes(), diskAfter, "only live records remain")
	st := e.Stats()
	assert.Equal(t, diskAfter, st.DiskBytes)
	assert.Equal(t, h.liveBytes(), st.LiveBytes)
	assert.Zero(t, st.GarbageRatio)
	assert.Equal(t, 1, st.Segments)
	assert.Equal(t, 2, st.DataFiles)
	h.check(t, e)
	checkInvariants(t, fsys, testDir, e)

	require.NoError(t, e.Close())
	e = reopen(t, fsys, fsys, testDir, opts)
	h.check(t, e)
}

// TestCompact_KeepsWritesAfterTheMerge: writes after a merge land in the
// new active segment, and a second merge supersedes the first output
// (DD 2.4.2): only the newest compact_ file stays.
func TestCompact_KeepsWritesAfterTheMerge(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	h := buildCompactable(t, fsys, opts)
	e := openTest(t, fsys, opts)
	require.NoError(t, e.Compact(context.Background()))

	h.put(t, e, numKey(0), compactValue(2))
	h.del(t, e, numKey(1))
	h.put(t, e, "new", "value")
	active := activeID(t, e)
	require.NoError(t, e.Compact(context.Background()))
	requireCompactedLayout(t, fsys, active+1, active+2)
	h.check(t, e)

	require.NoError(t, e.Close())
	e = reopen(t, fsys, fsys, testDir, opts)
	h.check(t, e)
}

// TestCompact_EmptyEngine: merging nothing still leaves a valid directory.
func TestCompact_EmptyEngine(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	e := openTest(t, fsys, opts)
	require.NoError(t, e.Compact(context.Background()))
	requireCompactedLayout(t, fsys, 2, 3)
	assert.Zero(t, e.Stats().DiskBytes)
	require.NoError(t, e.Close())
	e = reopen(t, fsys, fsys, testDir, opts)
	assert.Zero(t, e.Stats().Keys)
}

// TestCompact_OnOSFS: the merge end to end on the real disk.
func TestCompact_OnOSFS(t *testing.T) {
	e, fsys, dir := openOnOSFS(t)
	fillOnOSFS(t, e)
	active := activeID(t, e)
	require.NoError(t, e.Compact(context.Background()))
	require.NoError(t, e.Close())

	names := mustList(t, fsys, dir)
	assert.Contains(t, names, mergedName(active+1))
	assert.NotContains(t, names, storage.SegmentName(1))
	e, err := Open(fsys, dir, testOptions(limits{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	checkInvariants(t, fsys, dir, e)
	assertValue(t, e, "key-00", "overwritten")
	_, err = e.Get([]byte("key-01"))
	require.ErrorIs(t, err, ErrKeyNotFound)
	assertValue(t, e, "key-29", osfsValue())
}

// TestCompact_StepOrder (DD 2.5.3, DD 2.5.6, DD 2.7.2; ARCHITECTURE §5.5),
// read from the SimFS operation log: the output is synced before its
// rename, the directory is synced after the rename and before any input is
// removed, and again after the last remove.
func TestCompact_StepOrder(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	buildCompactable(t, fsys, opts)
	e := openTest(t, fsys, opts)
	m := activeID(t, e) + 1
	mark := len(fsys.Log())
	require.NoError(t, e.Compact(context.Background()))
	ops := fsys.Log()[mark:]

	tmpName, dataName, dir := mergedTmpName(m), mergedName(m), filepath.Base(testDir)
	at := func(entry string) int {
		i := slices.Index(ops, entry)
		require.GreaterOrEqual(t, i, 0, "missing %q in %v", entry, ops)
		return i
	}
	syncTmp := at("sync " + tmpName)
	rename := at("rename " + tmpName + " " + dataName)
	assert.Less(t, syncTmp, rename, "fsync before rename")
	// The roll made m+1 the active segment; writes during the merge land
	// there, and the copy may have dropped records they replace.
	assert.Less(t, at("sync "+storage.SegmentName(m+1)), rename,
		"the active segment is synced before the commit (DD 2.5.3)")
	for _, op := range ops[:rename] {
		assert.False(t, strings.HasPrefix(op, "remove "), "nothing is removed before the rename: %q", op)
	}
	syncAfterRename := slices.Index(ops[rename:], "syncdir "+dir)
	require.GreaterOrEqual(t, syncAfterRename, 0, "SyncDir after the rename")
	syncAfterRename += rename

	var removes []int
	for i, op := range ops {
		if strings.HasPrefix(op, "remove ") {
			removes = append(removes, i)
		}
	}
	require.NotEmpty(t, removes)
	assert.Less(t, syncAfterRename, removes[0], "the rename is durable before any input is removed")
	assert.Less(t, at("sync "+dataName), removes[0], "the output is registered (sealed) before the drop")
	assert.Equal(t, "syncdir "+dir, ops[len(ops)-1], "SyncDir after the last remove")
}

// TestFault_Compact (DD 2.5.7, DD 2.7.3): a failed fsync of a file or the
// directory makes the engine read-only; any other failure leaves it
// writable with no .tmp left. Either way every key still reads back, and
// after reopen the state is unchanged. Call numbers count from Compact:
// the roll does sync 1, create 1 and syncdir 1; the active segment's sync
// before the commit is sync 2 (DD 2.5.3); the output sync 3, close 1,
// rename 1, syncdir 2; the hint create 3, sync 4, close 2, rename 2,
// syncdir 3; the register sync 5; the drop syncdir 4.
func TestFault_Compact(t *testing.T) {
	cases := []struct {
		name     string
		op       simfs.Op
		n        int
		want     error
		readOnly bool
	}{
		{"roll sync", simfs.OpSync, 1, ErrReadOnly, true},
		{"create tmp", simfs.OpCreate, 2, ErrCorrupt, false},
		{"write tmp", simfs.OpWrite, 3, ErrCorrupt, false},
		{"sync active segment", simfs.OpSync, 2, ErrReadOnly, true},
		{"sync tmp", simfs.OpSync, 3, ErrReadOnly, true},
		{"close tmp", simfs.OpClose, 1, ErrCorrupt, false},
		{"rename", simfs.OpRename, 1, ErrCorrupt, false},
		{"syncdir after rename", simfs.OpSyncDir, 2, ErrReadOnly, true},
		// sync 4 and syncdir 3 are the hint's: TestFault_CompactHint.
		{"register sync", simfs.OpSync, 5, ErrReadOnly, true},
		{"remove input", simfs.OpRemove, 1, ErrCorrupt, false},
		{"syncdir after drop", simfs.OpSyncDir, 4, ErrReadOnly, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fsys := simfs.New()
			opts := testOptions(limits{})
			h := buildCompactable(t, fsys, opts)
			e, err := Open(fsys, testDir, opts)
			require.NoError(t, err)

			fsys.FailNth(c.op, c.n, nil)
			err = e.Compact(context.Background())
			assert.False(t, fsys.Disarm(c.op), "the fault fired")
			requireTranslatedIO(t, err, simfs.ErrInjected)
			requireOnlyEngineError(t, err, c.want)
			assert.Equal(t, c.readOnly, e.Stats().ReadOnly)
			assert.NotContains(t, mustList(t, fsys, testDir), mergedTmpName(activeID(t, e)-1),
				"no .tmp is left behind")
			h.check(t, e)
			if !c.readOnly {
				h.put(t, e, "after", "fault") // still writable
				require.NoError(t, e.Compact(context.Background()), "the merge can be retried")
			}
			require.NoError(t, e.Close())

			e = reopen(t, fsys, fsys, testDir, opts)
			h.check(t, e)
		})
	}
}

// TestFault_CompactReadsAndShortWrites (DD 2.5.7, DD 2.2.1): a failed or
// short ReadAt of an input during the scan, a short write with a nil error
// on the .tmp, and a failed Open when the committed output is registered.
// Before the commit nothing changes and the engine stays writable; after it
// every key still reads back and a reopen yields the model.
func TestFault_CompactReadsAndShortWrites(t *testing.T) {
	cases := []struct {
		name  string
		op    simfs.Op
		arm   func(fsys *simfs.SimFS)
		retry bool // the merge can be retried on the same engine
	}{
		{"read input", simfs.OpReadAt, func(f *simfs.SimFS) { f.FailNth(simfs.OpReadAt, 1, nil) }, true},
		{"short read of input", simfs.OpReadAt, func(f *simfs.SimFS) { f.FailNthPartial(simfs.OpReadAt, 1, nil, 5) }, true},
		{"short write of tmp", simfs.OpWrite, func(f *simfs.SimFS) { f.FailNthPartial(simfs.OpWrite, 3, nil, 7) }, true},
		{"open output in register", simfs.OpOpen, func(f *simfs.SimFS) { f.FailNth(simfs.OpOpen, 1, nil) }, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fsys := simfs.New()
			opts := testOptions(limits{})
			h := buildCompactable(t, fsys, opts)
			e, err := Open(fsys, testDir, opts)
			require.NoError(t, err)

			c.arm(fsys)
			err = e.Compact(context.Background())
			require.Error(t, err)
			assert.False(t, fsys.Disarm(c.op), "the fault fired")
			assert.NotContains(t, mustList(t, fsys, testDir), mergedTmpName(activeID(t, e)-1),
				"no .tmp is left behind")
			h.check(t, e)
			if c.retry {
				assert.False(t, e.Stats().ReadOnly, "a failed read or write keeps the engine writable")
				h.put(t, e, "after", "fault")
				require.NoError(t, e.Compact(context.Background()), "the merge can be retried")
				h.check(t, e)
			}
			require.NoError(t, e.Close())

			e = reopen(t, fsys, fsys, testDir, opts)
			h.check(t, e)
		})
	}
}

// TestFault_RegisterAfterCommitMakesReadOnly (DD 2.5.7, DD 2.4.2; found by
// DD 3.4 property 1): a merge whose output is committed but cannot be
// registered leaves an output that supersedes its window on disk while the
// window is still served. A later step could then write an output nested in
// it with a higher ID, which recovery rejects. So the engine turns
// read-only, and a reopen recovers the model, for a full merge and a step.
func TestFault_RegisterAfterCommitMakesReadOnly(t *testing.T) {
	for _, step := range []bool{false, true} {
		t.Run(fmt.Sprintf("step=%v", step), func(t *testing.T) {
			fsys := simfs.New()
			opts := testOptions(limits{})
			h := buildCompactable(t, fsys, opts)
			e, err := Open(fsys, testDir, opts)
			require.NoError(t, err)

			fsys.FailNth(simfs.OpOpen, 1, nil) // the only Open of a merge is Register's
			var ran bool
			if step {
				ran, err = e.CompactStep(context.Background())
				require.True(t, ran, "buildCompactable leaves a window for a step")
			} else {
				err = e.Compact(context.Background())
			}
			assert.False(t, fsys.Disarm(simfs.OpOpen), "the fault fired")
			requireTranslatedIO(t, err, simfs.ErrInjected)
			requireOnlyEngineError(t, err, ErrReadOnly)
			assert.True(t, e.Stats().ReadOnly)
			_, err = e.CompactStep(context.Background())
			requireOnlyEngineError(t, err, ErrReadOnly)
			h.check(t, e)
			require.NoError(t, e.Close(), "a damaged store is not fsynced again (DD 2.7.3), only closed")

			h.check(t, reopen(t, fsys, fsys, testDir, opts))
		})
	}
}

// TestFault_CompactNoSpace (DD 2.5.7, DD 2.3.3.3): a full disk during the
// copy gives ErrNoSpace, removes the .tmp and leaves the engine writable.
func TestFault_CompactNoSpace(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	h := buildCompactable(t, fsys, opts)
	e := openTest(t, fsys, opts)
	fsys.SetQuota(totalFileSize(t, fsys, testDir) + 300) // room for about one record
	err := e.Compact(context.Background())
	requireOnlyEngineError(t, err, ErrNoSpace)
	assert.False(t, e.Stats().ReadOnly)
	for _, name := range mustList(t, fsys, testDir) {
		assert.False(t, strings.HasSuffix(name, ".tmp"), "left %s", name)
	}
	h.check(t, e)

	fsys.SetQuota(simfs.NoQuota)
	require.NoError(t, e.Compact(context.Background()), "the merge can be retried")
	h.check(t, e)
}

// TestCompact_RefusedWhenReadOnlyOrClosed (DD 2.3.3.2, DD 2.7.3): a
// read-only engine refuses to merge without touching the disk, and a closed
// one returns ErrClosed.
func TestCompact_RefusedWhenReadOnlyOrClosed(t *testing.T) {
	e, fsys := openSim(t)
	require.NoError(t, e.Put([]byte("k"), []byte("v")))
	makeReadOnly(t, e, fsys)
	before := snapshot(t, fsys, testDir)
	requireOnlyEngineError(t, e.Compact(context.Background()), ErrReadOnly)
	assert.Equal(t, before, snapshot(t, fsys, testDir))

	require.NoError(t, e.Close())
	requireOnlyEngineError(t, e.Compact(context.Background()), ErrClosed)
}
