package engine

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs"
)

// These tests run the engine on the real disk to catch drift between SimFS
// and OSFS. Each checks one behavior; the SimFS tests cover the details.

// osfsKeys records of an osfsValue each are about 9.6 KiB: at least two
// rolls at 4 KiB.
const osfsKeys = 30

// osfsValue is the 300-byte value fillOnOSFS writes.
func osfsValue() string { return strings.Repeat("v", 300) }

// openOnOSFS opens an engine in a fresh nested directory on the real disk.
func openOnOSFS(t *testing.T) (*Engine, vfs.OSFS, string) {
	t.Helper()
	fsys := vfs.OSFS{}
	dir := filepath.Join(t.TempDir(), "nested", "data")
	e, err := Open(fsys, dir, testOptions(limits{}))
	require.NoError(t, err)
	return e, fsys, dir
}

// fillOnOSFS puts osfsKeys keys, overwrites key-00 and deletes key-01.
func fillOnOSFS(t *testing.T, e *Engine) {
	t.Helper()
	for i := range osfsKeys {
		require.NoError(t, e.Put(fmt.Appendf(nil, "key-%02d", i), []byte(osfsValue())))
	}
	require.NoError(t, e.Put([]byte("key-00"), []byte("overwritten")))
	require.NoError(t, e.Delete([]byte("key-01")))
}

func TestEngine_OSFSOpenCreatesDirAndTakesLock(t *testing.T) {
	e, fsys, dir := openOnOSFS(t)

	_, err := Open(fsys, dir, testOptions(limits{}))
	require.ErrorIs(t, err, ErrLocked, "a second Open on the same dir")

	require.NoError(t, e.Close())
	requireLockFree(t, fsys, dir)
}

func TestEngine_OSFSPutGetDelete(t *testing.T) {
	e, _, _ := openOnOSFS(t)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	fillOnOSFS(t, e)

	require.ErrorIs(t, e.Delete([]byte("key-01")), ErrKeyNotFound)
	assertValue(t, e, "key-00", "overwritten")
	_, err := e.Get([]byte("key-01"))
	require.ErrorIs(t, err, ErrKeyNotFound)
	for i := 2; i < osfsKeys; i++ {
		assertValue(t, e, fmt.Sprintf("key-%02d", i), osfsValue())
	}
}

func TestEngine_OSFSRollKeepsFilesUnderSegmentSize(t *testing.T) {
	e, fsys, dir := openOnOSFS(t)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	fillOnOSFS(t, e)

	files := dataFiles(t, fsys, dir)
	require.GreaterOrEqual(t, len(files), 3, "about 9.6 KiB at 4 KiB per segment")
	assert.Equal(t, storage.SegmentName(firstSegmentID), files[0])
	for _, name := range files {
		assert.LessOrEqual(t, fileSize(t, fsys, dir, name), int64(testSegmentSize), name)
	}
}

func TestEngine_OSFSStatsMatchDisk(t *testing.T) {
	e, fsys, dir := openOnOSFS(t)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	fillOnOSFS(t, e)

	st := e.Stats()
	assert.Equal(t, osfsKeys-1, st.Keys)
	assert.Equal(t, totalFileSize(t, fsys, dir), st.DiskBytes)
	wantLive := recordSize("key-00", "overwritten") + int64(osfsKeys-2)*recordSize("key-02", osfsValue())
	assert.Equal(t, wantLive, st.LiveBytes)
}

func TestEngine_OSFSCloseIsIdempotentAndFinal(t *testing.T) {
	e, _, _ := openOnOSFS(t)
	require.NoError(t, e.Put([]byte("k"), []byte("v")))

	require.NoError(t, e.Close())
	require.NoError(t, e.Close(), "a second Close")
	require.ErrorIs(t, e.Put([]byte("k"), []byte("v")), ErrClosed)
}
