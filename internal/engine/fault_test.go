package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// TestFault_FailedAppendIsRolledBack (DD 2.3.1.7): a failed or short append
// is truncated away; the key keeps its old state and the engine stays
// writable.
func TestFault_FailedAppendIsRolledBack(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		partial int // bytes the failed write applies
		wantErr error
	}{
		// Rolled back and still writable: ErrIO is the catch-all for an I/O
		// error no row names (DD 2.3.3.4).
		{"write error", simfs.ErrInjected, 0, ErrIO},
		{"short write", simfs.ErrInjected, 10, ErrIO},
		{"no space after a partial write", vfs.ErrNoSpace, 5, ErrNoSpace},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e, fsys := openSim(t)
			require.NoError(t, e.Put([]byte("old"), []byte("v1")))
			sizeBefore := totalFileSize(t, fsys, testDir)
			statsBefore := e.Stats()

			fsys.FailNthPartial(simfs.OpWrite, 1, tc.err, tc.partial)
			err := e.Put([]byte("new"), []byte("v2"))
			require.ErrorIs(t, err, tc.err, "the cause stays in the chain")
			requireOnlyEngineError(t, err, tc.wantErr)

			assert.Equal(t, sizeBefore, totalFileSize(t, fsys, testDir), "partial bytes must be truncated away")
			assert.Equal(t, statsBefore, e.Stats(), "KeyDir and counters must be unchanged")
			checkReadOnlyOwner(t, e)
			_, err = e.Get([]byte("new"))
			require.ErrorIs(t, err, ErrKeyNotFound)

			// The engine stays writable and the next record lands where the failed one would have.
			require.NoError(t, e.Put([]byte("new"), []byte("v2")))
			assertValue(t, e, "old", "v1")
			assertValue(t, e, "new", "v2")
			assert.Equal(t, sizeBefore+recordSize("new", "v2"), totalFileSize(t, fsys, testDir))
		})
	}
}

func TestFault_FailedTombstoneKeepsKey(t *testing.T) {
	e, fsys := openSim(t)
	require.NoError(t, e.Put([]byte("k"), []byte("v")))
	statsBefore := e.Stats()

	fsys.FailNthPartial(simfs.OpWrite, 1, simfs.ErrInjected, 3)
	requireTranslatedIO(t, e.Delete([]byte("k")), simfs.ErrInjected)

	assertValue(t, e, "k", "v")
	assert.Equal(t, statsBefore, e.Stats())
	checkReadOnlyOwner(t, e)
	require.NoError(t, e.Delete([]byte("k")))
}

// TestFault_DeleteDamageMakesReadOnly (DD 2.3.1.7, DD 2.7.3): a Delete
// takes the commit path of Put, and each failure that damages the store
// fails it the same way: ErrReadOnly with the cause in the chain, KeyDir
// unchanged (the key still reads), and every later write refused.
func TestFault_DeleteDamageMakesReadOnly(t *testing.T) {
	tests := []struct {
		name    string
		sync    SyncPolicy
		key     string // the key deleted; "fill" makes the Delete roll
		arm     func(*simfs.SimFS)
		wantSeg []string // data files after the failure
	}{
		{"failed batch fsync", SyncAlways, "k", func(f *simfs.SimFS) {
			f.FailNth(simfs.OpSync, 1, nil)
		}, []string{storage.SegmentName(1)}},
		{"failed truncate after a failed append", SyncInterval, "k", func(f *simfs.SimFS) {
			f.FailNthPartial(simfs.OpWrite, 1, simfs.ErrInjected, 4)
			f.FailNth(simfs.OpTruncate, 1, nil)
		}, []string{storage.SegmentName(1)}},
		{"failed seal fsync on roll", SyncInterval, "fill", func(f *simfs.SimFS) {
			f.FailNth(simfs.OpSync, 1, nil)
		}, []string{storage.SegmentName(1)}},
		{"failed directory sync on roll", SyncInterval, "fill", func(f *simfs.SimFS) {
			f.FailNth(simfs.OpSyncDir, 1, nil)
		}, []string{storage.SegmentName(1), storage.SegmentName(2)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fsys := simfs.New()
			opts := testOptions(limits{})
			opts.Sync = tc.sync
			e := openTest(t, fsys, opts)
			want := "v"
			if tc.key == "fill" { // segment 1 is full, so the tombstone rolls
				fillFirstSegment(t, e)
				want = strings.Repeat("f", fillValueLen)
			} else {
				require.NoError(t, e.Put([]byte(tc.key), []byte(want)))
			}
			before := e.Stats()

			tc.arm(fsys)
			err := e.Delete([]byte(tc.key))
			requireOnlyEngineError(t, err, ErrReadOnly)
			require.ErrorIs(t, err, simfs.ErrInjected, "the cause stays in the chain")

			assert.True(t, e.Stats().ReadOnly)
			checkReadOnlyOwner(t, e)
			assert.Equal(t, tc.wantSeg, dataFiles(t, fsys, testDir))
			assertValue(t, e, tc.key, want)
			assert.Equal(t, before.Keys, e.Stats().Keys, "KeyDir unchanged")
			assert.Equal(t, before.LiveBytes, e.Stats().LiveBytes, "KeyDir unchanged")
			requireOnlyEngineError(t, e.Delete([]byte(tc.key)), ErrReadOnly)
			requireOnlyEngineError(t, e.Put([]byte("x"), []byte("y")), ErrReadOnly)
		})
	}
}

func TestFault_FailedTruncateMakesReadOnly(t *testing.T) {
	e, fsys := openSim(t)
	require.NoError(t, e.Put([]byte("k"), []byte("v")))
	statsBefore := e.Stats()

	fsys.FailNthPartial(simfs.OpWrite, 1, simfs.ErrInjected, 4)
	fsys.FailNth(simfs.OpTruncate, 1, nil)
	err := e.Put([]byte("new"), []byte("v2"))
	require.ErrorIs(t, err, ErrReadOnly)
	require.ErrorIs(t, err, simfs.ErrInjected)

	assert.True(t, e.Stats().ReadOnly)
	checkReadOnlyOwner(t, e)
	require.ErrorIs(t, e.Put([]byte("x"), []byte("y")), ErrReadOnly)
	require.ErrorIs(t, e.Delete([]byte("k")), ErrReadOnly)
	require.ErrorIs(t, e.Delete([]byte("absent")), ErrReadOnly, "read-only wins over not-found")

	assertValue(t, e, "k", "v")
	statsBefore.ReadOnly = true
	assert.Equal(t, statsBefore, e.Stats(), "KeyDir and counters must be unchanged")
}

func TestFault_FailedRollSyncMakesReadOnly(t *testing.T) {
	e, fsys := openSim(t)
	fillFirstSegment(t, e)
	statsBefore := e.Stats()

	fsys.FailNth(simfs.OpSync, 1, nil)
	require.ErrorIs(t, e.Put([]byte("roll"), []byte("v")), ErrReadOnly)

	assert.True(t, e.Stats().ReadOnly)
	checkReadOnlyOwner(t, e)
	assert.Equal(t, []string{storage.SegmentName(1)}, dataFiles(t, fsys, testDir),
		"no new segment after a failed seal")
	_, err := e.Get([]byte("roll"))
	require.ErrorIs(t, err, ErrKeyNotFound)
	assertValue(t, e, "fill", strings.Repeat("f", fillValueLen))
	statsBefore.ReadOnly = true
	assert.Equal(t, statsBefore, e.Stats())
}

func TestFault_FailedRollCreateKeepsEngineWritable(t *testing.T) {
	e, fsys := openSim(t)
	fillFirstSegment(t, e)
	statsBefore := e.Stats()

	fsys.FailNth(simfs.OpCreate, 1, nil)
	requireTranslatedIO(t, e.Put([]byte("roll"), []byte("v")), simfs.ErrInjected)

	assert.False(t, e.Stats().ReadOnly)
	checkReadOnlyOwner(t, e)
	assert.Equal(t, statsBefore, e.Stats())

	require.NoError(t, e.Put([]byte("roll"), []byte("v")))
	assert.Equal(t, []string{storage.SegmentName(1), storage.SegmentName(2)}, dataFiles(t, fsys, testDir))
	assertValue(t, e, "roll", "v")
}

func TestFault_FailedRollSyncDirMakesReadOnly(t *testing.T) {
	e, fsys := openSim(t)
	fillFirstSegment(t, e)

	fsys.FailNth(simfs.OpSyncDir, 1, nil)
	require.ErrorIs(t, e.Put([]byte("roll"), []byte("v")), ErrReadOnly)

	assert.True(t, e.Stats().ReadOnly)
	checkReadOnlyOwner(t, e)
	_, err := e.Get([]byte("roll"))
	require.ErrorIs(t, err, ErrKeyNotFound)
}

// TestFault_ReadErrorIsTranslated (DD 2.3.3.4): a read I/O error leaves Get
// as ErrIO, not ErrCorrupt (no byte was checked), with the cause in the
// chain, and changes nothing.
func TestFault_ReadErrorIsTranslated(t *testing.T) {
	e, fsys := openSim(t)
	require.NoError(t, e.Put([]byte("k"), []byte("v")))

	fsys.FailNth(simfs.OpReadAt, 1, nil)
	_, err := e.Get([]byte("k"))
	requireTranslatedIO(t, err, simfs.ErrInjected)
	requireOnlyEngineError(t, err, ErrIO)
	assert.False(t, e.Stats().ReadOnly, "a failed read does not damage the store")
	checkReadOnlyOwner(t, e)

	assertValue(t, e, "k", "v")
}

func TestFault_OpenFailureReleasesLock(t *testing.T) {
	tests := []struct {
		name    string
		op      simfs.Op
		nth     int
		wantErr error
	}{
		{"list", simfs.OpList, 1, ErrIO}, // catch-all, DD 2.3.3.4
		{"create first segment", simfs.OpCreate, 1, ErrIO},
		// The parent syncs come first; this one is the active segment's.
		{"sync directory", simfs.OpSyncDir, openParentSyncs + 1, ErrReadOnly},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fsys := simfs.New()
			require.NoError(t, fsys.MkdirAll(testDir))
			fsys.FailNth(tc.op, tc.nth, nil)

			_, err := Open(fsys, testDir, testOptions(limits{}))
			require.ErrorIs(t, err, simfs.ErrInjected)
			requireOnlyEngineError(t, err, tc.wantErr)

			requireLockFree(t, fsys, testDir)
		})
	}
}

// TestFault_RegisterSyncFails: recovery seals each replayed file with an
// fsync (DD 2.4.5). If it fails Open fails, releases LOCK and leaves the data
// alone, and the next Open recovers everything.
func TestFault_RegisterSyncFails(t *testing.T) {
	fsys := simfs.New()
	h, _, _ := buildMultiSegment(t, fsys, testDir)
	before := snapshot(t, fsys, testDir)

	fsys.FailNth(simfs.OpSync, 1, nil) // no torn tail: the first sync is Register's
	_, err := Open(fsys, testDir, testOptions(limits{}))
	requireTranslatedIO(t, err, simfs.ErrInjected)
	requireLockFree(t, fsys, testDir)
	assert.Equal(t, before, snapshot(t, fsys, testDir))

	h.check(t, reopen(t, fsys, fsys, testDir, testOptions(limits{})))
}

// TestFault_CreateDirectory: a failed MkdirAll, or a failed fsync of the
// parent of either directory on the path, fails Open before LOCK is taken
// (DD 2.4.1, DD 2.7.3).
func TestFault_CreateDirectory(t *testing.T) {
	tests := []struct {
		name   string
		op     simfs.Op
		nth    int
		exists bool // the data directory is already there
	}{
		{"mkdir", simfs.OpMkdirAll, 1, false},
		{"sync parent of data dir", simfs.OpSyncDir, 1, false},
		{"sync root", simfs.OpSyncDir, openParentSyncs, false},
		// An existing directory's parent is synced too (DD 2.7.2).
		{"sync parent of existing data dir", simfs.OpSyncDir, 1, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fsys := simfs.New()
			if tc.exists {
				require.NoError(t, fsys.MkdirAll(testDir))
			}
			fsys.FailNth(tc.op, tc.nth, nil)

			_, err := Open(fsys, testDir, testOptions(limits{}))
			requireTranslatedIO(t, err, simfs.ErrInjected)
			names, err := fsys.List(testDir)
			if !errors.Is(err, fs.ErrNotExist) {
				require.NoError(t, err)
				assert.NotContains(t, names, lockFileName, "LOCK must not be taken")
			}

			e := reopen(t, fsys, fsys, testDir, testOptions(limits{}))
			require.NoError(t, e.Put([]byte("k"), []byte("v")))
		})
	}
}

func TestFault_CloseSyncFailure(t *testing.T) {
	fsys := simfs.New()
	e, err := Open(fsys, testDir, testOptions(limits{}))
	require.NoError(t, err)
	require.NoError(t, e.Put([]byte("k"), []byte("v")))

	fsys.FailNth(simfs.OpSync, 1, nil)
	err = e.Close()
	require.ErrorIs(t, err, simfs.ErrInjected)
	require.ErrorIs(t, err, ErrReadOnly, "DD 2.7.3: a failed fsync is fatal for writes")
	assert.True(t, e.Stats().ReadOnly)
	checkReadOnlyOwner(t, e)

	requireLockFree(t, fsys, testDir)
	require.NoError(t, e.Close(), "a second Close is a no-op even after a failed one")
	require.ErrorIs(t, e.Put([]byte("k"), []byte("v")), ErrClosed)
	_, err = e.Get([]byte("k"))
	require.ErrorIs(t, err, ErrClosed)
}

// The torn Put of DD 3.3 scenario 1.
const tornKey = "torn"

var tornValue = strings.Repeat("t", 100)

// tearPoints are the bytes of the torn record that land before the crash.
func tearPoints() []struct {
	name string
	at   int64
} {
	return []struct {
		name string
		at   int64
	}{
		{"inside the header", storage.HeaderSize / 2},
		{"right after the header", storage.HeaderSize},
		{"inside the value", recordSize(tornKey, tornValue) - 10},
	}
}

// tornPut fills fsys through an engine, then tears a Put after at bytes. It
// returns the history and the stats the restarted engine must match.
func tornPut(tb testing.TB, fsys *simfs.SimFS, opts Options, at int64) (*history, Stats) {
	tb.Helper()
	e, err := Open(fsys, testDir, opts)
	require.NoError(tb, err)
	h := newHistory()
	for i := range 20 { // ~4.6 KiB: at least one roll
		h.put(tb, e, numKey(i), strings.Repeat("x", 200))
	}
	h.put(tb, e, numKey(0), "overwritten")
	h.del(tb, e, numKey(3))
	statsBefore := e.Stats()

	fsys.TearAt(fsys.BytesWritten() + at)
	err = e.Put([]byte(tornKey), []byte(tornValue))
	require.ErrorIs(tb, err, simfs.ErrCrashed)
	require.True(tb, fsys.Crashed())
	// The truncate failed too, so the engine refuses further writes.
	want := statsBefore
	want.ReadOnly = true
	assert.Equal(tb, want, e.Stats(), "KeyDir and counters must be unchanged")
	checkReadOnlyOwner(tb, e)
	require.ErrorIs(tb, e.Put([]byte("after"), []byte("crash")), ErrReadOnly)
	require.Error(tb, e.Close(), "every handle died in the crash")
	return h, statsBefore
}

// checkTornPutGone reopens after the restart: the torn record is cut from
// disk (DD 2.4.4, DD 2.4.5), every acknowledged write survives, and the key
// can be written again.
func checkTornPutGone(tb testing.TB, fsys *simfs.SimFS, opts Options, h *history, statsBefore Stats) {
	tb.Helper()
	e := reopen(tb, fsys, fsys, testDir, opts)
	_, err := e.Get([]byte(tornKey))
	require.ErrorIs(tb, err, ErrKeyNotFound)
	h.check(tb, e)
	assert.Equal(tb, statsBefore.LiveBytes, e.Stats().LiveBytes)
	assert.Equal(tb, statsBefore.DiskBytes, totalFileSize(tb, fsys, testDir),
		"the torn bytes are gone from disk")

	h.put(tb, e, tornKey, tornValue)
	h.check(tb, e)
}

// TestCrash_PartialWriteProcessCrash (DD 3.3 scenario 1, DD 2.4.4): a torn Put, then a
// process crash that keeps every byte of the torn record that landed.
func TestCrash_PartialWriteProcessCrash(t *testing.T) {
	for _, tp := range tearPoints() {
		t.Run(tp.name, func(t *testing.T) {
			fsys := simfs.New()
			opts := testOptions(limits{})
			h, statsBefore := tornPut(t, fsys, opts, tp.at)
			fsys.Restart(simfs.KeepAll)
			checkTornPutGone(t, fsys, opts, h, statsBefore)
		})
	}
}

// TestCrash_PartialWritePowerLoss (DD 3.3 scenario 1 with item 4, DD 2.4.4): under
// sync=always, a torn Put and then a power loss that keeps part of the torn
// record. Everything acknowledged was synced, so only torn bytes are at risk;
// a recovery that kept the tail would fail here.
func TestCrash_PartialWritePowerLoss(t *testing.T) {
	const attempts = 20 // the chance that every draw keeps nothing is negligible
	rng := testRand(t)
	for _, tp := range tearPoints() {
		t.Run(tp.name, func(t *testing.T) {
			opts := testOptions(limits{})
			opts.Sync = SyncAlways
			for range attempts {
				fsys := simfs.New()
				h, statsBefore := tornPut(t, fsys, opts, tp.at)
				fsys.Restart(simfs.KeepUnsyncedPrefix(rand.New(rand.NewPCG(rng.Uint64(), 0))))
				kept := totalFileSize(t, fsys, testDir) - statsBefore.DiskBytes
				require.LessOrEqual(t, kept, tp.at, "only torn bytes were unsynced")
				if kept == 0 {
					continue // the power loss took the whole torn record; draw again
				}
				t.Logf("power loss kept %d of %d torn bytes", kept, tp.at)
				checkTornPutGone(t, fsys, opts, h, statsBefore)
				return
			}
			require.Fail(t, "no power loss kept part of the torn record", "%d attempts", attempts)
		})
	}
}

// TestFault_NoSpace is DD 3.3 scenario 3 (DD 2.3.1.7, DD 2.3.3.3): a write
// that does not fit on a nearly full disk fails cleanly and leaves the
// engine fully usable.
func TestFault_NoSpace(t *testing.T) {
	const (
		quota      = 1_000_000 // 1 MB
		fillTarget = 999_000   // about 999 KB
		bigValue   = 10 << 10  // 10 KB: cannot fit
	)
	fsys := simfs.New()
	opts := testOptions(limits{})
	opts.MaxSegmentSize = 64 << 10
	e := openTest(t, fsys, opts)
	fsys.SetQuota(quota)

	h := newHistory()
	value := strings.Repeat("v", 1000)
	for i := 0; e.Stats().DiskBytes+recordSize(numKey(i), value) <= fillTarget; i++ {
		h.put(t, e, numKey(i), value)
	}
	require.Greater(t, e.Stats().DiskBytes, int64(fillTarget-2*len(value)), "disk must be nearly full")
	statsBefore := e.Stats()
	sizeBefore := totalFileSize(t, fsys, testDir)

	err := e.Put([]byte("big"), make([]byte, bigValue))
	require.ErrorIs(t, err, ErrNoSpace)
	require.ErrorIs(t, err, vfs.ErrNoSpace, "the cause stays in the chain")

	assert.Equal(t, statsBefore, e.Stats(), "KeyDir and counters unchanged, engine still writable")
	assert.Equal(t, sizeBefore, totalFileSize(t, fsys, testDir), "the partial write was truncated away")
	_, err = e.Get([]byte("big"))
	require.ErrorIs(t, err, ErrKeyNotFound)

	h.put(t, e, "small", "s")
	h.check(t, e)

	require.NoError(t, e.Close())
	h.check(t, reopen(t, fsys, fsys, testDir, opts))
}

// TestCrash_PowerLoss (DD 2.7.1) drops unsynced bytes on restart. sync=always loses no
// acked write; sync=never may lose a suffix but recovers an exact prefix.
func TestCrash_PowerLoss(t *testing.T) {
	t.Run("sync=always keeps every acknowledged write", func(t *testing.T) {
		fsys := simfs.New()
		opts := testOptions(limits{})
		opts.Sync = SyncAlways
		e, err := Open(fsys, testDir, opts)
		require.NoError(t, err)
		h := newHistory()
		for _, o := range mixedOps() {
			if o.del {
				h.del(t, e, o.key)
			} else {
				h.put(t, e, o.key, o.value)
			}
		}

		fsys.Restart(simfs.LoseUnsynced)
		require.Error(t, e.Close(), "every handle died in the power loss")
		h.check(t, reopen(t, fsys, fsys, testDir, opts))
	})

	t.Run("sync=never recovers a prefix", func(t *testing.T) {
		fsys := simfs.New()
		opts := testOptions(limits{})
		opts.Sync = SyncNever
		e, err := Open(fsys, testDir, opts)
		require.NoError(t, err)
		ops := mixedOps()
		for _, o := range ops {
			if o.del {
				require.NoError(t, e.Delete([]byte(o.key)))
			} else {
				require.NoError(t, e.Put([]byte(o.key), []byte(o.value)))
			}
		}
		require.Greater(t, len(dataFiles(t, fsys, testDir)), 2, "rolls must have synced some segments")

		fsys.Restart(simfs.LoseUnsynced)
		require.Error(t, e.Close(), "every handle died in the power loss")
		e2 := reopen(t, fsys, fsys, testDir, opts)

		got := recoveredState(t, e2, ops)
		p := longestMatchingPrefix(ops, got)
		require.GreaterOrEqual(t, p, 0, "recovered state %v is no prefix of the history", got)
		assert.Positive(t, p, "segments sealed by a roll were synced and must survive")
		assert.Less(t, p, len(ops), "the unsynced active segment must be lost")
	})
}

// op is one acknowledged write in a power-loss history.
type op struct {
	key, value string
	del        bool
}

// mixedOps is a deterministic history of puts, overwrites and deletes over
// 15 keys, long enough to roll 4 KiB segments several times.
func mixedOps() []op {
	var ops []op
	live := make(map[string]bool)
	for i := range 60 {
		key := numKey(i % 15)
		if i%7 == 6 && live[key] {
			ops = append(ops, op{key: key, del: true})
			delete(live, key)
			continue
		}
		ops = append(ops, op{key: key, value: fmt.Sprintf("v%02d-%s", i, strings.Repeat("p", 150))})
		live[key] = true
	}
	return ops
}

// recoveredState reads every key the history touched back from e and checks
// e holds no other keys.
func recoveredState(tb testing.TB, e *Engine, ops []op) map[string]string {
	tb.Helper()
	got := make(map[string]string)
	for _, o := range ops {
		v, err := e.Get([]byte(o.key))
		if errors.Is(err, ErrKeyNotFound) {
			continue
		}
		require.NoError(tb, err)
		got[o.key] = string(v)
	}
	require.Equal(tb, len(got), e.Stats().Keys)
	return got
}

// longestMatchingPrefix returns the largest p such that applying ops[:p] to
// an empty store yields want, or -1 if no prefix does.
func longestMatchingPrefix(ops []op, want map[string]string) int {
	model := make(map[string]string)
	best := -1
	for p := 0; ; p++ {
		if maps.Equal(model, want) {
			best = p
		}
		if p == len(ops) {
			return best
		}
		if o := ops[p]; o.del {
			delete(model, o.key)
		} else {
			model[o.key] = o.value
		}
	}
}

// fillValueLen makes one "fill" record take the whole 4 KiB first segment.
const fillValueLen = testSegmentSize - storage.HeaderSize - len("fill")

// fillFirstSegment fills segment 1 exactly, so the next Put must roll.
func fillFirstSegment(tb testing.TB, e *Engine) {
	tb.Helper()
	require.NoError(tb, e.Put([]byte("fill"), []byte(strings.Repeat("f", fillValueLen))))
	_, size, ok := e.store.Active()
	require.True(tb, ok)
	require.Equal(tb, int64(testSegmentSize), size)
}
