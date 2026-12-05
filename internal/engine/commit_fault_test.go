package engine

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Fault and crash tests for batches that cross a segment roll or die mid-way
// (DD 2.3.1.4, DD 2.3.1.7, DD 2.7.1, DD 2.7.3). With 4 KiB segments and
// 1000-byte values, the blocker plus three frames fit in segment 1 and the
// fourth frame rolls.

const batchValueLen = 1000

func batchValue(c string) string { return strings.Repeat(c, batchValueLen) }

// rollBatchOps are five Puts: a, b and c land in segment 1, d rolls, e follows d.
func rollBatchOps(e *Engine) (keys []string, ops []func() error) {
	keys = []string{"a", "b", "c", "d", "e"}
	for _, k := range keys {
		ops = append(ops, putOp(e, k, batchValue(k)))
	}
	return keys, ops
}

// writeSyncLog is the log of data-file writes, syncs and creates after mark,
// as "<op> <base>" entries.
func writeSyncLog(log []string, mark int) []string {
	var out []string
	for _, entry := range log[mark:] {
		word, base, _ := strings.Cut(entry, " ")
		if _, ok, err := storage.ParseFileName(base); err != nil || !ok {
			continue
		}
		if word == "write" || word == "sync" || word == "create" {
			out = append(out, entry)
		}
	}
	return out
}

// TestFault_CommitRollSealFsyncFailsMidBatch (DD 2.7.2, DD 2.7.3, DD 2.3.1.7):
// the seal fsync of a roll in the middle of a batch fails. Frames a, b and c
// were already appended to the old segment, yet every request of the batch
// gets ErrReadOnly and KeyDir does not change. A power loss afterwards leaves
// exactly the acknowledged state.
func TestFault_CommitRollSealFsyncFailsMidBatch(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	opts.Sync = SyncAlways
	g := newBatchGate(&opts)
	e, err := Open(fsys, testDir, opts)
	require.NoError(t, err)
	require.NoError(t, e.Put([]byte("k"), []byte("before")))

	keys, ops := rollBatchOps(e)
	// The blocker's batch fsync is still ahead when arm runs (it follows
	// afterAppend): sync 1 is the blocker's, sync 2 is the roll's seal.
	arm := func() { fsys.FailNth(simfs.OpSync, 2, nil) }
	errs, blockerErr := g.run(t, e, arm, ops...)

	require.NoError(t, blockerErr)
	for i, err := range errs {
		require.ErrorIs(t, err, ErrReadOnly, "request %s", keys[i])
	}
	assert.True(t, e.Stats().ReadOnly)
	checkReadOnlyOwner(t, e)
	for _, k := range keys {
		_, err := e.Get([]byte(k))
		require.ErrorIs(t, err, ErrKeyNotFound, k)
	}
	assertValue(t, e, "k", "before")
	assertValue(t, e, blockerKey, "b")
	assert.Equal(t, 2, e.Stats().Keys)
	assert.Equal(t, []string{storage.SegmentName(1)}, dataFiles(t, fsys, testDir),
		"no new segment after a failed seal")
	require.ErrorIs(t, e.Put([]byte("later"), []byte("v")), ErrReadOnly)
	require.NoError(t, e.Close())

	fsys.Restart(simfs.LoseUnsynced)
	e = reopen(t, fsys, fsys, testDir, opts)
	assertValue(t, e, "k", "before")
	assertValue(t, e, blockerKey, "b")
	for _, k := range keys {
		_, err := e.Get([]byte(k))
		require.ErrorIs(t, err, ErrKeyNotFound, k, "unacknowledged and unsynced")
	}
	assert.Equal(t, 2, e.Stats().Keys)
}

// TestFault_CommitRollMidBatchSyncAlways (DD 2.3.1.4, DD 2.7.2): under
// SyncAlways a roll in the middle of a batch seals (fsyncs) the old segment
// before the new one gets a byte, and the batch fsync covers only the new
// segment. Every acknowledged write survives a power loss.
func TestFault_CommitRollMidBatchSyncAlways(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	opts.Sync = SyncAlways
	g := newBatchGate(&opts)
	e, err := Open(fsys, testDir, opts)
	require.NoError(t, err)

	keys, ops := rollBatchOps(e)
	mark := len(fsys.Log())
	errs, blockerErr := g.run(t, e, nil, ops...)
	require.NoError(t, blockerErr)
	for i, err := range errs {
		require.NoError(t, err, keys[i])
	}

	s1, s2 := storage.SegmentName(1), storage.SegmentName(2)
	assert.Equal(t, []string{
		"write " + s1, "sync " + s1, // blocker and its batch fsync
		"write " + s1, "write " + s1, "write " + s1, // a, b, c
		"sync " + s1, "create " + s2, // seal, then the new segment
		"write " + s2, "write " + s2, "sync " + s2, // d, e, one batch fsync
	}, writeSyncLog(fsys.Log(), mark))
	require.NoError(t, e.Close())

	fsys.Restart(simfs.LoseUnsynced)
	e = reopen(t, fsys, fsys, testDir, opts)
	assertValue(t, e, blockerKey, "b")
	for _, k := range keys {
		assertValue(t, e, k, batchValue(k))
	}
	assert.Equal(t, 1+len(keys), e.Stats().Keys)
}

// TestCrash_CommitMidBatchFailedWriteThenRestart (DD 2.3.1.7, DD 2.4.4,
// DD 2.7.1): a write fails mid-batch and its truncate fails too, so the store
// is damaged with a torn tail on disk. After a process crash or a power loss
// the tail is cut, everything acknowledged is readable, the failed and later
// requests are absent, and a frame that landed before the failure may or may
// not survive (its outcome was unknown to the caller).
func TestCrash_CommitMidBatchFailedWriteThenRestart(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mode     simfs.RestartMode
		mayKeepA bool
	}{
		{"process crash keeps unsynced frame", simfs.KeepAll, true},
		{"power loss drops unsynced frame", simfs.LoseUnsynced, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fsys := simfs.New()
			opts := testOptions(limits{})
			opts.Sync = SyncAlways
			g := newBatchGate(&opts)
			e, err := Open(fsys, testDir, opts)
			require.NoError(t, err)
			require.NoError(t, e.Put([]byte("k"), []byte("before")))

			arm := func() {
				fsys.FailNthPartial(simfs.OpWrite, 2, simfs.ErrInjected, 13)
				fsys.FailNth(simfs.OpTruncate, 1, nil)
			}
			errs, blockerErr := g.run(t, e, arm,
				putOp(e, "a", "1"), putOp(e, "b", "2"), putOp(e, "c", "3"), delOp(e, "k"))
			require.NoError(t, blockerErr)
			for i, err := range errs {
				require.ErrorIs(t, err, ErrReadOnly, "request %d", i)
			}
			assertValue(t, e, "k", "before")
			require.NoError(t, e.Close())

			fsys.Restart(tc.mode)
			e = reopen(t, fsys, fsys, testDir, opts)
			assertValue(t, e, "k", "before")
			assertValue(t, e, blockerKey, "b")
			for _, k := range []string{"b", "c"} {
				_, err := e.Get([]byte(k))
				require.ErrorIs(t, err, ErrKeyNotFound, k)
			}
			keys := 2
			if _, err := e.Get([]byte("a")); err == nil {
				require.True(t, tc.mayKeepA, "a was never synced")
				assertValue(t, e, "a", "1")
				keys++
			}
			assert.Equal(t, keys, e.Stats().Keys)
			require.NoError(t, e.Put([]byte("b"), []byte("again")), "the reopened store is writable")
		})
	}
}

// TestCrash_CommitTornMidBatch (DD 2.3.1.7, DD 2.4.4, DD 3.3 scenario 1): the
// process dies inside the second frame of a batch. Every request fails, the
// torn tail is cut on reopen, and everything acknowledged before the batch
// is still there, also after a further power loss (DD 3.3 scenario 4).
func TestCrash_CommitTornMidBatch(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	opts.Sync = SyncAlways
	g := newBatchGate(&opts)
	e, err := Open(fsys, testDir, opts)
	require.NoError(t, err)
	require.NoError(t, e.Put([]byte("k"), []byte("before")))

	arm := func() {
		fsys.TearAt(fsys.BytesWritten() + recordSize("a", "1") + 10)
	}
	errs, blockerErr := g.run(t, e, arm, putOp(e, "a", "1"), putOp(e, "b", "2"), putOp(e, "c", "3"))
	require.NoError(t, blockerErr)
	require.True(t, fsys.Crashed())
	for i, err := range errs {
		require.Error(t, err, "request %d", i)
	}
	require.ErrorIs(t, errs[1], simfs.ErrCrashed)
	assert.True(t, e.Stats().ReadOnly)
	checkReadOnlyOwner(t, e)
	assert.Equal(t, 2, e.Stats().Keys, "KeyDir holds only the acknowledged keys")
	require.Error(t, e.Close(), "every handle died in the crash")

	fsys.Restart(simfs.KeepAll)
	e = reopen(t, fsys, fsys, testDir, opts)
	assertValue(t, e, "k", "before")
	assertValue(t, e, blockerKey, "b")
	for _, k := range []string{"b", "c"} {
		_, getErr := e.Get([]byte(k))
		require.ErrorIs(t, getErr, ErrKeyNotFound, k)
	}
	require.NoError(t, e.Close())

	fsys.Restart(simfs.LoseUnsynced)
	e = reopen(t, fsys, fsys, testDir, opts)
	assertValue(t, e, "k", "before")
	assertValue(t, e, blockerKey, "b")
	_, err = e.Get([]byte("b"))
	require.ErrorIs(t, err, ErrKeyNotFound)
}
