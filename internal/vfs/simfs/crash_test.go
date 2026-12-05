package simfs_test

import (
	"flag"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// seedFlag seeds randomized tests; re-run with -seed=<logged seed>.
var seedFlag = flag.Uint64("seed", 1, "seed for randomized simfs tests")

func testRand(tb testing.TB) *rand.Rand {
	tb.Helper()
	seed := *seedFlag
	tb.Logf("seed=%d", seed)
	return rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
}

// durableDB makes /db durable and returns s, so tests start from a synced
// directory.
func durableDB(t *testing.T) *simfs.SimFS {
	t.Helper()
	s := simfs.New()
	require.NoError(t, s.MkdirAll("/db"))
	require.NoError(t, s.SyncDir("/"))
	return s
}

// TestRestart_KeepAll is a process crash (DD 3.3): every byte and every
// directory operation survives, and unsynced work stays unsynced, so a later
// power loss can still undo it.
func TestRestart_KeepAll(t *testing.T) {
	t.Parallel()
	s := durableDB(t)
	f := create(t, s, "/db/a", "hello")
	require.NoError(t, s.SyncDir("/db"))
	require.NoError(t, f.Sync())
	write(t, f, " world")
	create(t, s, "/db/pending", "p")

	s.Crash()
	s.Restart(simfs.KeepAll)
	assertList(t, s, "/db", "a", "pending")
	assertContent(t, open(t, s, "/db/a"), "hello world")
	assertSynced(t, s, "/db/a", 5)

	s.Restart(simfs.LoseUnsynced) // a power loss after the restart
	assertList(t, s, "/db", "a")
	assertContent(t, open(t, s, "/db/a"), "hello")
}

func TestRestart_NilModeIsKeepAll(t *testing.T) {
	t.Parallel()
	s := durableDB(t)
	create(t, s, "/db/a", "abc")
	s.Restart(nil)
	assertContent(t, open(t, s, "/db/a"), "abc")
}

// TestRestart_LoseUnsyncedUndoesPendingDirOps (DD 3.3 item 5): Create,
// Rename, Remove and MkdirAll not followed by SyncDir of their directory are
// undone by a power loss; synced ones stay.
func TestRestart_LoseUnsyncedUndoesPendingDirOps(t *testing.T) {
	t.Parallel()
	s := durableDB(t)
	for _, name := range []string{"/db/old", "/db/gone", "/db/kept"} {
		f := create(t, s, name, name)
		require.NoError(t, f.Sync())
	}
	require.NoError(t, s.SyncDir("/db"))

	create(t, s, "/db/new", "new")                       // pending create
	require.NoError(t, s.Rename("/db/old", "/db/moved")) // pending rename
	require.NoError(t, s.Remove("/db/gone"))             // pending remove
	require.NoError(t, s.MkdirAll("/db/sub/deeper"))     // pending dirs
	require.NoError(t, s.SyncDir("/db/sub"))             // syncs deeper's entry, but sub is not durable
	create(t, s, "/db/sub/deeper/x", "x")
	require.NoError(t, s.SyncDir("/db/sub/deeper"))
	assertList(t, s, "/db", "kept", "moved", "new", "sub")

	s.Restart(simfs.LoseUnsynced)
	assertList(t, s, "/db", "gone", "kept", "old")
	assertContent(t, open(t, s, "/db/old"), "/db/old")
	assertContent(t, open(t, s, "/db/gone"), "/db/gone")
	_, err := s.List("/db/sub")
	require.Error(t, err, "a directory whose parent was not synced is gone, with its subtree")
}

// TestRestart_RenameReplacingTarget: a rename over an existing file is undone
// by a power loss before SyncDir and kept after it.
func TestRestart_RenameReplacingTarget(t *testing.T) {
	t.Parallel()
	for _, synced := range []bool{false, true} {
		s := durableDB(t)
		f := create(t, s, "/db/a.tmp", "data")
		require.NoError(t, f.Sync())
		old := create(t, s, "/db/a", "old")
		require.NoError(t, old.Sync())
		require.NoError(t, s.SyncDir("/db"))
		require.NoError(t, s.Rename("/db/a.tmp", "/db/a"))
		if synced {
			require.NoError(t, s.SyncDir("/db"))
		}

		s.Restart(simfs.LoseUnsynced)
		if synced {
			assertList(t, s, "/db", "a")
			assertContent(t, open(t, s, "/db/a"), "data")
		} else {
			assertList(t, s, "/db", "a", "a.tmp")
			assertContent(t, open(t, s, "/db/a"), "old")
		}
	}
}

// TestRestart_LoseUnsyncedSetsSyncedToSize: after a power loss what survived
// is on disk, so a second power loss loses nothing more.
func TestRestart_LoseUnsyncedSetsSyncedToSize(t *testing.T) {
	t.Parallel()
	s := durableDB(t)
	f := create(t, s, "/db/a", "abc")
	require.NoError(t, s.SyncDir("/db"))
	require.NoError(t, f.Sync())
	write(t, f, "def")
	s.Restart(simfs.LoseUnsynced)
	assertSynced(t, s, "/db/a", 3)
	s.Restart(simfs.LoseUnsynced)
	assertContent(t, open(t, s, "/db/a"), "abc")
}

// TestRestart_KeepUnsyncedPrefix (DD 3.3 item 4): each file keeps its synced
// bytes plus a random prefix of the rest; the same seed gives the same result.
func TestRestart_KeepUnsyncedPrefix(t *testing.T) {
	t.Parallel()
	const files, unsynced = 8, 50
	build := func() *simfs.SimFS {
		s := durableDB(t)
		for i := range files {
			name := "/db/" + string(rune('a'+i))
			f := create(t, s, name, "synced")
			require.NoError(t, f.Sync())
			write(t, f, string(make([]byte, unsynced)))
		}
		require.NoError(t, s.SyncDir("/db"))
		return s
	}
	sizes := func(s *simfs.SimFS) []int64 {
		var out []int64
		for i := range files {
			size, err := open(t, s, "/db/"+string(rune('a'+i))).Size()
			require.NoError(t, err)
			out = append(out, size)
		}
		return out
	}

	rng := testRand(t)
	seed := rng.Uint64()
	first, second := build(), build()
	first.Restart(simfs.KeepUnsyncedPrefix(rand.New(rand.NewPCG(seed, 0))))
	second.Restart(simfs.KeepUnsyncedPrefix(rand.New(rand.NewPCG(seed, 0))))
	got := sizes(first)
	assert.Equal(t, got, sizes(second), "the same seed keeps the same prefixes")

	inner := false
	for i, size := range got {
		assert.GreaterOrEqual(t, size, int64(len("synced")), "file %d keeps its synced bytes", i)
		assert.LessOrEqual(t, size, int64(len("synced")+unsynced), "file %d", i)
		inner = inner || (size > int64(len("synced")) && size < int64(len("synced")+unsynced))
		synced, err := first.SyncedSize("/db/" + string(rune('a'+i)))
		require.NoError(t, err)
		assert.Equal(t, size, synced, "what survived a power loss is on disk")
	}
	assert.True(t, inner, "with 8 files of 50 unsynced bytes some prefix is partial: %v", got)

	// Pending directory operations are undone in this mode too.
	create(t, first, "/db/pending", "p")
	first.Restart(simfs.KeepUnsyncedPrefix(rng))
	assert.NotContains(t, listNames(t, first, "/db"), "pending")
}

func listNames(t *testing.T, s *simfs.SimFS, dir string) []string {
	t.Helper()
	names, err := s.List(dir)
	require.NoError(t, err)
	return names
}
