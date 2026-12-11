package vfstest

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/vfs"
)

// The halves of the four vfs.FS promises that both implementations can show
// without a crash. The crash halves (what a power loss undoes) are SimFS
// unit tests, since OSFS cannot be power-cycled in a test, so nothing here
// holds SimFS's crash model to a real file system.
//
// What SimFS does not model, so no test on it can show the engine copes:
//   - garbage after a power loss: a real file system may leave zeroed or
//     stale blocks in the unsynced part of a file, or extend it with them;
//     SimFS keeps either none or a prefix of the bytes written. Recovery
//     classifies such bytes like any other damage (DD 2.4.4), which its
//     tests reach by writing the bytes themselves;
//   - data lost after a failed fsync: a real kernel may drop the dirty pages
//     of a failed fsync, so a later fsync succeeds without them; SimFS keeps
//     them. The engine never retries an fsync (DD 2.7.3) and refuses writes
//     instead, so it does not rely on either behavior.

// testPromiseTruncateUndoesWrite (promise 1): the caller's remedy for a
// partial write works. Truncating back to the old size removes the appended
// bytes, and the next Write lands at the old end.
func testPromiseTruncateUndoesWrite(t *testing.T, fsys vfs.FS, dir string) {
	f := create(t, fsys, filepath.Join(dir, "a"), filePrefix)
	write(t, f, "partial")
	require.NoError(t, f.Truncate(int64(len(filePrefix))))
	assertContent(t, f, filePrefix)
	write(t, f, "!")
	assertContent(t, f, filePrefix+"!")
}

// testPromiseSizeCountsUnsynced (promise 2): Size includes unsynced bytes, on
// the writing handle and on another one.
func testPromiseSizeCountsUnsynced(t *testing.T, fsys vfs.FS, dir string) {
	name := filepath.Join(dir, "a")
	f := create(t, fsys, name, filePrefix)
	require.NoError(t, f.Sync())
	write(t, f, "unsynced")
	want := int64(len(filePrefix + "unsynced"))
	assertSize(t, f, want)
	assertSize(t, open(t, fsys, name), want)
}

// testPromiseNamespaceBeforeSyncDir (promise 3): Create, Rename and Remove
// are visible at once; SyncDir then succeeds and changes nothing visible.
func testPromiseNamespaceBeforeSyncDir(t *testing.T, fsys vfs.FS, dir string) {
	create(t, fsys, filepath.Join(dir, "a"), filePrefix)
	create(t, fsys, filepath.Join(dir, "b"), "")
	assertList(t, fsys, dir, "a", "b")
	require.NoError(t, fsys.Rename(filepath.Join(dir, "a"), filepath.Join(dir, "c")))
	require.NoError(t, fsys.Remove(filepath.Join(dir, "b")))
	assertList(t, fsys, dir, "c")

	require.NoError(t, fsys.SyncDir(dir))
	assertList(t, fsys, dir, "c")
	assertContent(t, open(t, fsys, filepath.Join(dir, "c")), filePrefix)
}

// testPromiseMkdirThenSyncParent (promise 4): the caller's step after
// MkdirAll, syncing each new directory's parent, works on every level.
func testPromiseMkdirThenSyncParent(t *testing.T, fsys vfs.FS, dir string) {
	nested := filepath.Join(dir, "x", "y")
	require.NoError(t, fsys.MkdirAll(nested))
	require.NoError(t, fsys.SyncDir(dir))
	require.NoError(t, fsys.SyncDir(filepath.Join(dir, "x")))
	require.NoError(t, fsys.SyncDir(nested), "a new directory can be synced itself")
	assertList(t, fsys, dir, "x")
	assertList(t, fsys, nested)
}
