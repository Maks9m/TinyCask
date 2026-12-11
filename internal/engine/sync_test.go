package engine

import (
	"bytes"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// deadlockGuard bounds a wait that only a bug can make long. It detects a
// hang; it never orders goroutines.
const deadlockGuard = 10 * time.Second

func TestOpen_RejectsBadSyncOptions(t *testing.T) {
	tests := []struct {
		name string
		opts Options
		want string // in the message, so an unrelated Open failure cannot pass
	}{
		{"unknown policy", Options{Sync: SyncNever + 1}, "unknown sync policy SyncPolicy(3)"},
		{"negative interval", Options{SyncInterval: -time.Second}, "SyncInterval -1s is negative"},
		// DD 2.8.3: an interval only makes sense with the interval policy.
		{"interval with always", Options{Sync: SyncAlways, SyncInterval: time.Second},
			"SyncInterval 1s is only valid with sync policy interval, not always"},
		{"interval with never", Options{Sync: SyncNever, SyncInterval: time.Second},
			"SyncInterval 1s is only valid with sync policy interval, not never"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fsys := simfs.New()
			_, err := Open(fsys, testDir, tc.opts)
			require.ErrorContains(t, err, tc.want)
			_, err = fsys.List(testDir)
			require.ErrorIs(t, err, fs.ErrNotExist, "bad options are rejected before touching the disk")
		})
	}
}

func TestSync_PolicyString(t *testing.T) {
	assert.Equal(t, "interval", SyncInterval.String())
	assert.Equal(t, "always", SyncAlways.String())
	assert.Equal(t, "never", SyncNever.String())
	assert.Equal(t, "SyncPolicy(9)", SyncPolicy(9).String())
}

func TestSync_AlwaysSyncsBeforeReturning(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	opts.Sync = SyncAlways
	e := openTest(t, fsys, opts)

	for i := range 20 { // rolls at least once
		require.NoError(t, e.Put([]byte(numKey(i)), []byte(strings.Repeat("a", 200))))
		assertActiveSynced(t, e, fsys)
	}
	require.NoError(t, e.Delete([]byte(numKey(0))))
	assertActiveSynced(t, e, fsys)
}

// TestSync_AlwaysFailedSyncMakesReadOnly (DD 2.7.3): under SyncAlways a
// failed batch fsync makes the engine read-only and the write is not
// applied in memory.
func TestSync_AlwaysFailedSyncMakesReadOnly(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	opts.Sync = SyncAlways
	e := openTest(t, fsys, opts)
	require.NoError(t, e.Put([]byte("k"), []byte("v")))
	keysBefore, liveBefore := e.Stats().Keys, e.Stats().LiveBytes

	fsys.FailNth(simfs.OpSync, 1, nil)
	err := e.Put([]byte("new"), []byte("v2"))
	require.ErrorIs(t, err, ErrReadOnly)
	require.ErrorIs(t, err, simfs.ErrInjected)

	assert.True(t, e.Stats().ReadOnly)
	checkReadOnlyOwner(t, e)
	assert.Equal(t, keysBefore, e.Stats().Keys, "KeyDir must not point at an unsynced record")
	assert.Equal(t, liveBefore, e.Stats().LiveBytes)
	_, err = e.Get([]byte("new"))
	require.ErrorIs(t, err, ErrKeyNotFound)
	assertValue(t, e, "k", "v")
	require.ErrorIs(t, e.Put([]byte("x"), []byte("y")), ErrReadOnly)
	require.ErrorIs(t, e.Delete([]byte("k")), ErrReadOnly)
}

// rollUnderSyncNever opens an engine with SyncNever, fills segment 1
// exactly and puts one more record, which rolls to segment 2.
func rollUnderSyncNever(t *testing.T) (*Engine, *simfs.SimFS) {
	t.Helper()
	fsys := simfs.New()
	e, err := Open(fsys, testDir, testOptions(limits{}, withSync(SyncNever)))
	require.NoError(t, err)
	fillFirstSegment(t, e)
	require.NoError(t, e.Put([]byte("next"), []byte("v")))
	require.Equal(t, uint32(2), activeID(t, e), "the Put rolled")
	return e, fsys
}

// DD 2.7: under SyncNever an append is not fsynced by itself.
func TestSync_NeverDoesNotSyncAnAppend(t *testing.T) {
	fsys := simfs.New()
	e := openTest(t, fsys, testOptions(limits{}, withSync(SyncNever)))
	require.NoError(t, e.Put([]byte("first"), []byte("v")))
	assert.Zero(t, syncedSize(t, fsys, storage.SegmentName(1)), "no fsync before a roll")
}

// DD 2.7, DD 2.7.2: under SyncNever a roll seals a synced segment, and the
// new active segment is not synced yet.
func TestSync_NeverSyncsTheSegmentARollSeals(t *testing.T) {
	e, fsys := rollUnderSyncNever(t)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	seg1, seg2 := storage.SegmentName(1), storage.SegmentName(2)
	assert.Equal(t, fileSize(t, fsys, testDir, seg1), syncedSize(t, fsys, seg1), "a roll seals a synced segment")
	assert.Zero(t, syncedSize(t, fsys, seg2), "the new active segment is not synced yet")
}

// DD 2.7: under SyncNever Close syncs the active segment.
func TestSync_NeverSyncsTheActiveSegmentAtClose(t *testing.T) {
	e, fsys := rollUnderSyncNever(t)
	require.NoError(t, e.Close())
	seg2 := storage.SegmentName(2)
	assert.Equal(t, fileSize(t, fsys, testDir, seg2), syncedSize(t, fsys, seg2), "Close syncs the active segment")
}

func TestSync_IntervalTickerSyncsActiveSegment(t *testing.T) {
	fsys := simfs.New()
	tk := newManualTicker()
	opts := testOptions(limits{})
	tk.install(&opts)
	e, err := Open(fsys, testDir, opts)
	require.NoError(t, err)
	seg1 := storage.SegmentName(1)

	require.NoError(t, e.Put([]byte("a"), []byte("1")))
	assert.Zero(t, syncedSize(t, fsys, seg1), "nothing is synced before a tick")
	tk.tick()
	assert.Equal(t, fileSize(t, fsys, testDir, seg1), syncedSize(t, fsys, seg1))

	require.NoError(t, e.Put([]byte("b"), []byte("2")))
	assert.Less(t, syncedSize(t, fsys, seg1), fileSize(t, fsys, testDir, seg1))
	tk.tick()
	assert.Equal(t, fileSize(t, fsys, testDir, seg1), syncedSize(t, fsys, seg1))

	require.NoError(t, e.Close())
	assert.True(t, tk.stopped.Load(), "Close stops the ticker")
}

// TestSync_IntervalSyncRunsOutsideWriterLock blocks the background fsync
// inside Sync and shows a Put still completes meanwhile.
func TestSync_IntervalSyncRunsOutsideWriterLock(t *testing.T) {
	fsys := newGateFS()
	tk := newManualTicker()
	opts := testOptions(limits{})
	tk.install(&opts)
	e := openTest(t, fsys, opts)
	require.NoError(t, e.Put([]byte("a"), []byte("1")))

	fsys.armed.Store(true)
	tk.ticks <- time.Time{} // returns once syncLoop took the tick
	<-fsys.entered          // the fsync is now blocked inside Sync

	done := make(chan error, 1)
	go func() { done <- e.Put([]byte("b"), []byte("2")) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(deadlockGuard):
		t.Fatal("Put blocked behind the background fsync: the writer lock is held during Sync")
	}
	close(fsys.release)
	<-tk.done // the blocked sync has finished
	assertValue(t, e, "a", "1")
	assertValue(t, e, "b", "2")
}

func TestSync_IntervalFailedSyncMakesReadOnly(t *testing.T) {
	fsys := simfs.New()
	tk := newManualTicker()
	var logs bytes.Buffer
	opts := testOptions(limits{})
	tk.install(&opts)
	opts.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	e := openTest(t, fsys, opts)
	require.NoError(t, e.Put([]byte("k"), []byte("v")))

	fsys.FailNth(simfs.OpSync, 1, nil)
	tk.tick()

	assert.True(t, e.Stats().ReadOnly)
	checkReadOnlyOwner(t, e)
	assert.Contains(t, logs.String(), "background fsync failed")
	require.ErrorIs(t, e.Put([]byte("x"), []byte("y")), ErrReadOnly)
	assertValue(t, e, "k", "v")

	tk.tick() // a read-only engine has nothing to sync: no second failure
	assert.Equal(t, 1, strings.Count(logs.String(), "background fsync failed"))
}

// TestSync_IntervalBoundsPowerLoss (DD 2.7.1): a power loss keeps everything written
// before the last tick and drops what came after it.
func TestSync_IntervalBoundsPowerLoss(t *testing.T) {
	fsys := simfs.New()
	tk := newManualTicker()
	opts := testOptions(limits{}, withSync(SyncInterval))
	tk.install(&opts)
	e, err := Open(fsys, testDir, opts)
	require.NoError(t, err)

	h := newHistory()
	for i := range 5 {
		h.put(t, e, numKey(i), "before")
	}
	tk.tick()
	for i := 5; i < 10; i++ {
		require.NoError(t, e.Put([]byte(numKey(i)), []byte("after")))
	}

	fsys.Restart(simfs.LoseUnsynced)
	require.Error(t, e.Close(), "every handle died in the power loss")
	for i := 5; i < 10; i++ {
		h.gone[numKey(i)] = true
	}
	h.check(t, reopen(t, fsys, fsys, testDir, opts))
}

// TestSync_AlwaysWorksWithRealFsyncOnOSFS checks only that sync=always runs
// on the real disk: every per-batch fsync on a real file succeeds and a
// reopen returns the history. It cannot tell whether each batch was fsynced
// (Close syncs anyway); TestSync_AlwaysSyncsBeforeReturning checks that on
// SimFS.
func TestSync_AlwaysWorksWithRealFsyncOnOSFS(t *testing.T) {
	fsys := vfs.OSFS{}
	dir := filepath.Join(t.TempDir(), "data")
	opts := testOptions(limits{})
	opts.Sync = SyncAlways
	e, err := Open(fsys, dir, opts)
	require.NoError(t, err)
	h := newHistory()
	for i := range 20 {
		h.put(t, e, numKey(i), fmt.Sprintf("value-%d-%s", i, strings.Repeat("o", 200)))
	}
	h.del(t, e, numKey(4))
	require.NoError(t, e.Close())

	h.check(t, reopen(t, fsys, nil, dir, opts))
}

// manualTicker is an interval ticker the test drives by hand.
type manualTicker struct {
	ticks   chan time.Time // unbuffered: a send returns once syncLoop took it
	done    chan struct{}  // unbuffered: syncLoop reports each handled tick
	stopped atomic.Bool
}

func newManualTicker() *manualTicker {
	return &manualTicker{ticks: make(chan time.Time), done: make(chan struct{})}
}

// install makes opts use this ticker. Every tick must then be followed by a
// receive from done, which tick does.
func (m *manualTicker) install(opts *Options) {
	opts.newTicker = func(time.Duration) (<-chan time.Time, func()) {
		return m.ticks, func() { m.stopped.Store(true) }
	}
	opts.hooks.afterTick = func() { m.done <- struct{}{} }
}

// tick delivers one tick and returns after syncLoop has fully handled it.
func (m *manualTicker) tick() {
	m.ticks <- time.Time{}
	<-m.done
}

// gateFS blocks the first file Sync after armed is set until release is
// closed, signaling entered when the Sync starts.
type gateFS struct {
	vfs.FS
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func newGateFS() *gateFS {
	return &gateFS{FS: simfs.New(), entered: make(chan struct{}), release: make(chan struct{})}
}

func (g *gateFS) Create(name string) (vfs.File, error) {
	f, err := g.FS.Create(name)
	if err != nil {
		return nil, err
	}
	return &gateFile{File: f, fs: g}, nil
}

type gateFile struct {
	vfs.File
	fs *gateFS
}

func (f *gateFile) Sync() error {
	if f.fs.armed.CompareAndSwap(true, false) {
		close(f.fs.entered)
		<-f.fs.release
	}
	return f.File.Sync()
}

// activeID returns the active segment's ID.
func activeID(tb testing.TB, e *Engine) uint32 {
	tb.Helper()
	id, _, ok := e.store.Active()
	require.True(tb, ok)
	return id
}

// syncedSize returns how many bytes of a data file the last Sync made durable.
func syncedSize(tb testing.TB, fsys *simfs.SimFS, base string) int64 {
	tb.Helper()
	n, err := fsys.SyncedSize(filepath.Join(testDir, base))
	require.NoError(tb, err)
	return n
}

// assertActiveSynced checks the active segment is synced to its full size.
func assertActiveSynced(tb testing.TB, e *Engine, fsys *simfs.SimFS) {
	tb.Helper()
	base := storage.SegmentName(activeID(tb, e))
	assert.Equal(tb, fileSize(tb, fsys, testDir, base), syncedSize(tb, fsys, base), base)
}
