package storage

import (
	"errors"
	"flag"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/vfs"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Shared storage test fixtures. Fault tests run on SimFS and its one
// injector (ARCHITECTURE §11); a few tests stay on OSFS to catch drift.

// testStoreDir is the data directory on a test SimFS.
const testStoreDir = "/data"

// seedFlag seeds randomized tests; re-run with -seed=<logged seed>.
var seedFlag = flag.Uint64("seed", 1, "seed for randomized storage tests")

func testRand(tb testing.TB) *rand.Rand {
	tb.Helper()
	seed := *seedFlag
	tb.Logf("seed=%d", seed)
	return rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
}

// errInjected is the error storage tests arm SimFS faults with.
var errInjected = errors.New("injected fault")

// newSimDir returns a fresh SimFS holding an empty testStoreDir.
func newSimDir(tb testing.TB) (*simfs.SimFS, string) {
	tb.Helper()
	fsys := simfs.New()
	require.NoError(tb, fsys.MkdirAll(testStoreDir))
	return fsys, testStoreDir
}

// newTestStore returns a Store over a fresh SimFS, closed at cleanup (Close
// is idempotent, so tests may close it too).
func newTestStore(tb testing.TB) (*Store, *simfs.SimFS, string) {
	tb.Helper()
	fsys, dir := newSimDir(tb)
	s := NewStore(fsys, dir)
	tb.Cleanup(func() { require.NoError(tb, s.Close()) })
	return s, fsys, dir
}

// opsSince returns what fsys logged after the first n operations.
func opsSince(fsys *simfs.SimFS, n int) []string { return fsys.Log()[n:] }

// diskSize returns a file's length as the FS reports it, bypassing the Store.
func diskSize(tb testing.TB, fsys vfs.FS, path string) int64 {
	tb.Helper()
	f, err := fsys.Open(path)
	require.NoError(tb, err)
	defer func() { require.NoError(tb, f.Close()) }()
	size, err := f.Size()
	require.NoError(tb, err)
	return size
}

// listDir returns the sorted names in dir.
func listDir(tb testing.TB, fsys vfs.FS, dir string) []string {
	tb.Helper()
	names, err := fsys.List(dir)
	require.NoError(tb, err)
	return names
}
