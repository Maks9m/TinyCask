package engine

import (
	"context"
	"errors"
	"io/fs"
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

// requireOnlyEngineError checks err is want and no other engine sentinel,
// so a stage-2 row cannot sneak in beside a stage-1 ErrReadOnly.
func requireOnlyEngineError(tb testing.TB, err, want error) {
	tb.Helper()
	if !assertOnlyEngineError(tb, err, want) {
		tb.FailNow()
	}
}

// assertOnlyEngineError is requireOnlyEngineError without FailNow, for use
// in goroutines other than the test's.
func assertOnlyEngineError(tb testing.TB, err, want error) bool {
	tb.Helper()
	ok := assert.ErrorIs(tb, err, want)
	for _, other := range engineErrors() {
		if !errors.Is(other, want) { // sentinels: Is means the same one
			ok = assert.NotErrorIs(tb, err, other) && ok
		}
	}
	return ok
}

// requireTranslatedIO checks how a lower-layer I/O failure leaves the engine
// (DD 2.3.3.3-4): as ErrReadOnly if it left the store refusing writes,
// otherwise as ErrIO (the catch-all row of ARCHITECTURE §8), never as
// ErrCorrupt, with the cause kept in the chain either way.
func requireTranslatedIO(tb testing.TB, err, cause error, msgAndArgs ...any) {
	tb.Helper()
	require.ErrorIs(tb, err, cause, msgAndArgs...)
	want := ErrIO
	if errors.Is(err, ErrReadOnly) {
		want = ErrReadOnly
	}
	requireOnlyEngineError(tb, err, want)
}

// translateCase is one row of TestTranslate_Table: an operation, the
// lower-layer failure injected into it, and the engine error it must give.
type translateCase struct {
	name string
	// run sets up fsys, injects the failure and returns the operation's
	// error and the engine (nil if Open failed).
	run      func(t *testing.T, fsys *simfs.SimFS) (*Engine, error)
	want     error
	readOnly bool // Stats().ReadOnly afterwards
}

// openFor opens an engine for a row and closes it at the end of the test.
// A row that breaks Close calls it itself; the second Close is a no-op.
func openFor(t *testing.T, fsys *simfs.SimFS, opts Options) *Engine {
	t.Helper()
	e, err := Open(fsys, testDir, opts)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, e.Close()) })
	return e
}

func alwaysOptions() Options {
	opts := testOptions(limits{})
	opts.Sync = SyncAlways
	return opts
}

func putCases() []translateCase {
	return []translateCase{
		{"put: no space, rolled back", func(t *testing.T, fsys *simfs.SimFS) (*Engine, error) {
			e := openFor(t, fsys, testOptions(limits{}))
			fsys.SetQuota(totalFileSize(t, fsys, testDir) + 10)
			return e, e.Put([]byte("k"), []byte(strings.Repeat("v", 100)))
		}, ErrNoSpace, false},
		// The store refuses writes, so ErrReadOnly wins over ErrNoSpace (DD 2.3.3.3).
		{"put: no space and a failed truncate", func(t *testing.T, fsys *simfs.SimFS) (*Engine, error) {
			e := openFor(t, fsys, testOptions(limits{}))
			fsys.SetQuota(totalFileSize(t, fsys, testDir) + 10)
			fsys.FailNth(simfs.OpTruncate, 1, nil)
			return e, e.Put([]byte("k"), []byte(strings.Repeat("v", 100)))
		}, ErrReadOnly, true},
		{"put: write error and a failed truncate", func(t *testing.T, fsys *simfs.SimFS) (*Engine, error) {
			e := openFor(t, fsys, testOptions(limits{}))
			fsys.FailNthPartial(simfs.OpWrite, 1, simfs.ErrInjected, 3)
			fsys.FailNth(simfs.OpTruncate, 1, nil)
			return e, e.Put([]byte("k"), []byte("v"))
		}, ErrReadOnly, true},
		{"put: batch fsync fails", func(t *testing.T, fsys *simfs.SimFS) (*Engine, error) {
			e := openFor(t, fsys, alwaysOptions())
			fsys.FailNth(simfs.OpSync, 1, vfs.ErrNoSpace) // even a no-space fsync is fatal
			return e, e.Put([]byte("k"), []byte("v"))
		}, ErrReadOnly, true},
		{"put: roll's seal fsync fails", func(t *testing.T, fsys *simfs.SimFS) (*Engine, error) {
			e := openFor(t, fsys, testOptions(limits{}))
			fillFirstSegment(t, e)
			fsys.FailNth(simfs.OpSync, 1, nil)
			return e, e.Put([]byte("k"), []byte("v"))
		}, ErrReadOnly, true},
		{"put: roll's create runs out of space", func(t *testing.T, fsys *simfs.SimFS) (*Engine, error) {
			e := openFor(t, fsys, testOptions(limits{}))
			fillFirstSegment(t, e)
			fsys.FailNth(simfs.OpCreate, 1, vfs.ErrNoSpace)
			return e, e.Put([]byte("k"), []byte("v"))
		}, ErrNoSpace, false},
		{"put: roll's directory sync fails", func(t *testing.T, fsys *simfs.SimFS) (*Engine, error) {
			e := openFor(t, fsys, testOptions(limits{}))
			fillFirstSegment(t, e)
			fsys.FailNth(simfs.OpSyncDir, 1, nil)
			return e, e.Put([]byte("k"), []byte("v"))
		}, ErrReadOnly, true},
		{"put: file IDs exhausted", func(t *testing.T, fsys *simfs.SimFS) (*Engine, error) {
			e := openNearMaxID(t, fsys)
			return e, e.Put([]byte("k"), []byte("v"))
		}, ErrReadOnly, true},
		// The catch-all row: another I/O error of a rolled-back write is
		// ErrIO, not ErrCorrupt, since no stored byte was checked.
		{"put: other I/O error, rolled back", func(t *testing.T, fsys *simfs.SimFS) (*Engine, error) {
			e := openFor(t, fsys, testOptions(limits{}))
			fsys.FailNthPartial(simfs.OpWrite, 1, simfs.ErrInjected, 3)
			return e, e.Put([]byte("k"), []byte("v"))
		}, ErrIO, false},
	}
}

func otherCases() []translateCase {
	return []translateCase{
		{"delete: no space, rolled back", func(t *testing.T, fsys *simfs.SimFS) (*Engine, error) {
			e := openFor(t, fsys, testOptions(limits{}))
			require.NoError(t, e.Put([]byte("k"), []byte("v")))
			fsys.FailNthPartial(simfs.OpWrite, 1, vfs.ErrNoSpace, 5)
			return e, e.Delete([]byte("k"))
		}, ErrNoSpace, false},
		{"delete: no space and a failed truncate", func(t *testing.T, fsys *simfs.SimFS) (*Engine, error) {
			e := openFor(t, fsys, testOptions(limits{}))
			require.NoError(t, e.Put([]byte("k"), []byte("v")))
			fsys.FailNthPartial(simfs.OpWrite, 1, vfs.ErrNoSpace, 5)
			fsys.FailNth(simfs.OpTruncate, 1, nil)
			return e, e.Delete([]byte("k"))
		}, ErrReadOnly, true},
		{"delete: batch fsync fails", func(t *testing.T, fsys *simfs.SimFS) (*Engine, error) {
			e := openFor(t, fsys, alwaysOptions())
			require.NoError(t, e.Put([]byte("k"), []byte("v")))
			fsys.FailNth(simfs.OpSync, 1, nil)
			return e, e.Delete([]byte("k"))
		}, ErrReadOnly, true},
		{"get: flipped byte in the value", func(t *testing.T, fsys *simfs.SimFS) (*Engine, error) {
			e := openFor(t, fsys, testOptions(limits{}))
			require.NoError(t, e.Put([]byte("k"), []byte("value")))
			flipByte(t, fsys, testDir, storage.SegmentName(1), recordSize("k", "value")-1)
			_, err := e.Get([]byte("k"))
			return e, err
		}, ErrCorrupt, false},
		{"get: file never there", func(t *testing.T, fsys *simfs.SimFS) (*Engine, error) {
			e := openFor(t, fsys, testOptions(limits{}))
			require.NoError(t, e.Put([]byte("k"), []byte("v")))
			entry, _ := e.keydir.Get([]byte("k"))
			entry.FileID = 99
			e.keydir.Put([]byte("k"), entry)
			_, err := e.Get([]byte("k"))
			return e, err
		}, ErrCorrupt, false},
		{"get: other I/O error", func(t *testing.T, fsys *simfs.SimFS) (*Engine, error) {
			e := openFor(t, fsys, testOptions(limits{}))
			require.NoError(t, e.Put([]byte("k"), []byte("v")))
			fsys.FailNth(simfs.OpReadAt, 1, nil)
			_, err := e.Get([]byte("k"))
			return e, err
		}, ErrIO, false},
		{"get: store closed under it", func(t *testing.T, fsys *simfs.SimFS) (*Engine, error) {
			e := openFor(t, fsys, testOptions(limits{}))
			require.NoError(t, e.Put([]byte("k"), []byte("v")))
			require.NoError(t, e.store.Close()) // as if Close won the race after Get's check
			_, err := e.Get([]byte("k"))
			return e, err
		}, ErrClosed, false},
		{"open: LOCK held", func(t *testing.T, fsys *simfs.SimFS) (*Engine, error) {
			openFor(t, fsys, testOptions(limits{}))
			_, err := Open(fsys, testDir, testOptions(limits{}))
			return nil, err
		}, ErrLocked, false},
		{"open: malformed data file name", func(t *testing.T, fsys *simfs.SimFS) (*Engine, error) {
			writeDataFile(t, fsys, testDir, "seg_12.data", true)
			_, err := Open(fsys, testDir, testOptions(limits{}))
			return nil, err
		}, ErrCorrupt, false},
		// DD 2.1, Storage item 7: no ID is left for the new active segment.
		// The cause wraps no lower-layer sentinel, so only an explicit
		// ErrCorrupt keeps it out of the ErrIO catch-all.
		{"open: a name holds file ID 4294967295", func(t *testing.T, fsys *simfs.SimFS) (*Engine, error) {
			writeDataFile(t, fsys, testDir, storage.SegmentName(math.MaxUint32), true, putRec("k", "v"))
			_, err := Open(fsys, testDir, testOptions(limits{}))
			return nil, err
		}, ErrCorrupt, false},
		{"open: directory cannot be created", func(t *testing.T, fsys *simfs.SimFS) (*Engine, error) {
			fsys.FailNth(simfs.OpMkdirAll, 1, fs.ErrPermission)
			_, err := Open(fsys, testDir, testOptions(limits{}))
			return nil, err
		}, ErrIO, false},
		{"open: register fsync fails", func(t *testing.T, fsys *simfs.SimFS) (*Engine, error) {
			writeDataFile(t, fsys, testDir, storage.SegmentName(1), false, putRec("k", "v"))
			fsys.FailNth(simfs.OpSync, 1, nil)
			_, err := Open(fsys, testDir, testOptions(limits{}))
			return nil, err
		}, ErrReadOnly, false},
		{"open: active segment create runs out of space", func(t *testing.T, fsys *simfs.SimFS) (*Engine, error) {
			fsys.FailNth(simfs.OpCreate, 1, vfs.ErrNoSpace)
			_, err := Open(fsys, testDir, testOptions(limits{}))
			return nil, err
		}, ErrNoSpace, false},
		{"close: final fsync fails", func(t *testing.T, fsys *simfs.SimFS) (*Engine, error) {
			e := openFor(t, fsys, testOptions(limits{}))
			require.NoError(t, e.Put([]byte("k"), []byte("v")))
			fsys.FailNth(simfs.OpSync, 1, nil)
			return e, e.Close()
		}, ErrReadOnly, true},
	}
}

// TestTranslate_Table (DD 2.3.3.4, ARCHITECTURE §8): every operation ×
// injected lower-layer failure gives exactly the expected engine error, with
// the lower-layer cause still in the chain.
func TestTranslate_Table(t *testing.T) {
	for _, tc := range append(putCases(), otherCases()...) {
		t.Run(tc.name, func(t *testing.T) {
			fsys := simfs.New()
			e, err := tc.run(t, fsys)
			requireOnlyEngineError(t, err, tc.want)
			assert.NotEqual(t, tc.want, err, "the cause must stay in the chain")
			if e != nil {
				assert.Equal(t, tc.readOnly, e.Stats().ReadOnly)
				checkReadOnlyOwner(t, e)
			}
		})
	}
}

// TestTranslate_UnmatchedErrorIsIO (DD 2.3.3.4): no lower-layer error
// leaves the engine on its own. One no row names becomes ErrIO, never
// ErrCorrupt, or ErrReadOnly if the store refuses writes (stage 1); the
// cause stays in the chain. An engine error is returned as it is.
func TestTranslate_UnmatchedErrorIsIO(t *testing.T) {
	cause := errors.New("some I/O error")
	assert.Nil(t, translateAt(nil, false))

	got := translateAt(cause, true)
	requireOnlyEngineError(t, got, ErrIO)
	require.ErrorIs(t, got, cause)

	got = translateAt(cause, false)
	requireOnlyEngineError(t, got, ErrReadOnly)
	require.ErrorIs(t, got, cause)

	for _, sentinel := range engineErrors() {
		assert.Equal(t, sentinel, translate(sentinel), "%v", sentinel)
	}
}

// TestOpen_UnusableDirectoryIsAnIOError (DD 2.3.3.4): a data directory that
// cannot be created or used fails Open with ErrIO and the cause in the
// chain, never ErrCorrupt: no stored byte was read, so nothing failed
// validation. Once on SimFS (permission denied) and once on the real file
// system (a regular file where the directory should be).
func TestOpen_UnusableDirectoryIsAnIOError(t *testing.T) {
	t.Run("SimFS permission denied", func(t *testing.T) {
		fsys := simfs.New()
		fsys.FailNth(simfs.OpMkdirAll, 1, fs.ErrPermission)
		e, err := Open(fsys, testDir, testOptions(limits{}))
		assert.Nil(t, e)
		require.ErrorIs(t, err, fs.ErrPermission)
		requireOnlyEngineError(t, err, ErrIO)
	})
	t.Run("OSFS not a directory", func(t *testing.T) {
		fsys := vfs.OSFS{}
		path := filepath.Join(t.TempDir(), "file")
		f, err := fsys.Create(path)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		e, err := Open(fsys, path, testOptions(limits{}))
		assert.Nil(t, e)
		requireOnlyEngineError(t, err, ErrIO)
	})
}

// TestTranslate_Precedence (DD 2.3.3.2): ErrClosed → invalid argument →
// ErrReadOnly → ErrKeyNotFound, for every operation.
func TestTranslate_Precedence(t *testing.T) {
	fsys := simfs.New()
	e := openFor(t, fsys, testOptions(limits{key: 4, value: 4}))
	require.NoError(t, e.Put([]byte("k"), []byte("v")))

	// Writable: not found is the only reason.
	require.ErrorIs(t, e.Delete([]byte("absent")), ErrKeyNotFound)

	makeReadOnly(t, e, fsys)
	readOnly := []struct {
		name string
		err  error
		want error
	}{
		{"delete absent key", e.Delete([]byte("absent")), ErrReadOnly},
		{"delete present key", e.Delete([]byte("k")), ErrReadOnly},
		{"put", e.Put([]byte("k"), []byte("v")), ErrReadOnly},
		{"put empty key", e.Put(nil, []byte("v")), ErrInvalidKey},
		{"put key too large", e.Put([]byte("12345"), []byte("v")), ErrKeyTooLarge},
		{"put value too large", e.Put([]byte("k"), []byte("12345")), ErrValueTooLarge},
		{"delete empty key", e.Delete(nil), ErrInvalidKey},
		{"get still works", getErr(e, "k"), nil},
		{"get absent key", getErr(e, "absent"), ErrKeyNotFound},
	}
	for _, tc := range readOnly {
		if tc.want == nil {
			assert.NoError(t, tc.err, tc.name)
			continue
		}
		requireOnlyEngineError(t, tc.err, tc.want)
	}

	// Closed and read-only: ErrClosed wins over everything.
	require.NoError(t, e.Close())
	for name, err := range map[string]error{
		"put empty key":     e.Put(nil, []byte("v")),
		"put value too big": e.Put([]byte("k"), []byte("12345")),
		"put":               e.Put([]byte("k"), []byte("v")),
		"delete absent key": e.Delete([]byte("absent")),
		"delete empty key":  e.Delete(nil),
		"get":               getErr(e, "k"),
		"get empty key":     getErr(e, ""),
	} {
		t.Run(name, func(t *testing.T) { requireOnlyEngineError(t, err, ErrClosed) })
	}
}

func getErr(e *Engine, key string) error {
	_, err := e.Get([]byte(key))
	return err
}

// makeReadOnly damages the store with a failed write whose truncate fails.
func makeReadOnly(tb testing.TB, e *Engine, fsys *simfs.SimFS) {
	tb.Helper()
	fsys.FailNthPartial(simfs.OpWrite, 1, simfs.ErrInjected, 3)
	fsys.FailNth(simfs.OpTruncate, 1, nil)
	require.ErrorIs(tb, e.Put([]byte("dmg"), []byte("x")), ErrReadOnly)
	require.True(tb, e.Stats().ReadOnly)
}

// openNearMaxID opens an engine whose active segment has ID math.MaxUint32
// (DD 2.1, Storage item 7) and fills it, so the next Put must roll.
func openNearMaxID(t *testing.T, fsys *simfs.SimFS) *Engine {
	t.Helper()
	writeDataFile(t, fsys, testDir, storage.SegmentName(math.MaxUint32-1), true, putRec("old", "v"))
	e := openFor(t, fsys, testOptions(limits{}))
	id, _, ok := e.store.Active()
	require.True(t, ok)
	require.Equal(t, uint32(math.MaxUint32), id)
	require.NoError(t, e.Put([]byte("fill"), []byte(strings.Repeat("f", fillValueLen))))
	return e
}

// TestReadOnly_FileIDsExhausted (DD 2.1, Storage item 7): with no ID left
// for a roll the engine becomes read-only; reads keep working.
func TestReadOnly_FileIDsExhausted(t *testing.T) {
	fsys := simfs.New()
	e := openNearMaxID(t, fsys)

	err := e.Put([]byte("k"), []byte("v"))
	requireOnlyEngineError(t, err, ErrReadOnly)
	require.ErrorIs(t, err, storage.ErrIDsExhausted)
	assert.True(t, e.Stats().ReadOnly)
	checkReadOnlyOwner(t, e)
	assertValue(t, e, "old", "v")
	assertValue(t, e, "fill", strings.Repeat("f", fillValueLen))
	_, err = e.Get([]byte("k"))
	require.ErrorIs(t, err, ErrKeyNotFound)
	assert.Equal(t, []string{storage.SegmentName(math.MaxUint32 - 1), storage.SegmentName(math.MaxUint32)},
		dataFiles(t, fsys, testDir), "no file was created")
}

// TestReadOnly_CompactFileIDsExhausted (DD 2.1, Storage item 7): with no ID
// left for the output, Compact makes the engine read-only before touching
// any file; reads keep working.
func TestReadOnly_CompactFileIDsExhausted(t *testing.T) {
	fsys := simfs.New()
	e := openNearMaxID(t, fsys)
	before := dataFiles(t, fsys, testDir)

	err := e.Compact(context.Background())
	requireOnlyEngineError(t, err, ErrReadOnly)
	require.ErrorIs(t, err, storage.ErrIDsExhausted)
	assert.True(t, e.Stats().ReadOnly)
	checkReadOnlyOwner(t, e)
	assertValue(t, e, "old", "v")
	assert.Equal(t, before, dataFiles(t, fsys, testDir), "no file was created or removed")
}

// TestCompactStep_UsesTheLastFileID (DD 2.1, Storage item 7): math.MaxUint32
// itself is a valid ID; a step may take it for its output, and only the
// next reservation finds no ID left.
func TestCompactStep_UsesTheLastFileID(t *testing.T) {
	fsys := simfs.New()
	writeDataFile(t, fsys, testDir, storage.SegmentName(math.MaxUint32-2), true,
		putRec("old", "v"), putRec("old", "v"), putRec("old", "w"))
	e := openFor(t, fsys, testOptions(limits{}))
	require.Equal(t, uint32(math.MaxUint32-1), activeID(t, e))

	ran, err := e.CompactStep(context.Background())
	require.NoError(t, err)
	require.True(t, ran)
	assert.Contains(t, dataFiles(t, fsys, testDir),
		storage.CompactFile(storage.Interval{Lo: math.MaxUint32 - 2, Hi: math.MaxUint32 - 2}, math.MaxUint32).String())
	assertValue(t, e, "old", "w")
	assert.False(t, e.Stats().ReadOnly)
}

// TestReadOnly_StepFileIDsExhausted (DD 2.1, Storage item 7): a step that
// finds a window but no ID for its output makes the engine read-only before
// touching any file, like Compact.
func TestReadOnly_StepFileIDsExhausted(t *testing.T) {
	fsys := simfs.New()
	// Two of the three records are stale: the file is a window (DD 2.5.8).
	writeDataFile(t, fsys, testDir, storage.SegmentName(math.MaxUint32-1), true,
		putRec("old", "v"), putRec("old", "v"), putRec("old", "w"))
	e := openFor(t, fsys, testOptions(limits{}))
	before := dataFiles(t, fsys, testDir)

	ran, err := e.CompactStep(context.Background())
	assert.False(t, ran)
	requireOnlyEngineError(t, err, ErrReadOnly)
	require.ErrorIs(t, err, storage.ErrIDsExhausted)
	assert.True(t, e.Stats().ReadOnly)
	assertValue(t, e, "old", "w")
	assert.Equal(t, before, dataFiles(t, fsys, testDir), "no file was created or removed")
}

// TestReadOnly_DropSyncDirFailureIsSeenAtOnce (ARCHITECTURE §6): a Drop
// whose SyncDir fails damages the store outside any engine write path, and
// Stats().ReadOnly reports it at once because it reads the store.
func TestReadOnly_DropSyncDirFailureIsSeenAtOnce(t *testing.T) {
	e, fsys := openSim(t)
	fillFirstSegment(t, e)
	require.NoError(t, e.Put([]byte("k"), []byte("v"))) // rolls: segment 1 is sealed
	require.False(t, e.Stats().ReadOnly)

	fsys.FailNth(simfs.OpSyncDir, 1, nil)
	require.ErrorIs(t, e.store.Drop([]uint32{1}), storage.ErrStoreDamaged)

	assert.True(t, e.Stats().ReadOnly, "no engine write ran, yet Stats sees the damage")
	checkReadOnlyOwner(t, e)
	requireOnlyEngineError(t, e.Put([]byte("x"), []byte("y")), ErrReadOnly)
	assertValue(t, e, "k", "v")
}
