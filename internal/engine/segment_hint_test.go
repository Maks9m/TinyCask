package engine

import (
	"context"
	"encoding/binary"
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

// Segment hint files (DD 2.2.3): written by the engine's background writer
// after a roll and for sealed segments Open finds without one, used by
// recovery for every sealed segment but the last in replay order.

// queued returns the segment IDs waiting for the hint writer.
func queued(e *Engine) []uint32 {
	e.segmentHints.mu.Lock()
	defer e.segmentHints.mu.Unlock()
	return slices.Clone(e.segmentHints.pending)
}

// sealedSegmentIDs returns the IDs of the sealed seg_ files, in replay order.
func sealedSegmentIDs(e *Engine) []uint32 {
	var ids []uint32
	for _, f := range e.store.SealedFiles() {
		if f.Kind == storage.KindSegment {
			ids = append(ids, f.ID)
		}
	}
	return ids
}

// segmentHintNames returns seg_<id>.hint for each id.
func segmentHintNames(ids ...uint32) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = storage.SegmentHintName(id)
	}
	return out
}

// hintedDir builds buildCompactable's history and reopens it once to write
// the hint of every sealed segment, then closes. It returns the history
// and the IDs of the hinted segments; the last segment, active at the
// close, has none.
func hintedDir(tb testing.TB, sim *simfs.SimFS, opts Options) (*history, []uint32) {
	tb.Helper()
	h := buildCompactable(tb, sim, opts)
	e, err := Open(sim, testDir, opts)
	require.NoError(tb, err)
	ids := sealedSegmentIDs(e)
	writeSegmentHints(tb, e)
	require.NoError(tb, e.Close())
	require.Equal(tb, segmentHintNames(ids...), segmentHintFiles(tb, sim, testDir))
	return h, ids
}

// TestSegmentHint_RollQueuesTheSealedSegment (DD 2.2.3.1): a roll queues
// the segment it sealed, and the writer gives it a hint; the active
// segment never gets one (DD 1.2).
func TestSegmentHint_RollQueuesTheSealedSegment(t *testing.T) {
	e, sim := openSim(t)
	require.Empty(t, queued(e), "a fresh directory has no sealed segment")
	require.NoError(t, e.Put([]byte("a"), []byte("1")))
	active, _, ok := e.store.Active()
	require.True(t, ok)
	forceRoll(t, e)
	assert.Equal(t, []uint32{active}, queued(e))

	writeSegmentHints(t, e)
	assert.Equal(t, segmentHintNames(active), segmentHintFiles(t, sim, testDir))
	assert.True(t, e.store.Writable())
}

// TestSegmentHint_PushWhileWriterBusyLeavesAWakeup (DD 2.2.3.1): a roll
// that pushes while the writer is busy, so nobody is waiting on wake, must
// leave a signal behind. Otherwise a writer that has just found the queue
// empty goes to sleep with a segment queued. Pushes never block.
func TestSegmentHint_PushWhileWriterBusyLeavesAWakeup(t *testing.T) {
	q := newSegmentHintQueue()
	q.push(7)
	q.push(8)
	select {
	case <-q.wake:
	default:
		t.Fatal("a push with no waiting writer left no wakeup")
	}
	for _, want := range []uint32{7, 8} {
		id, ok := q.pop()
		require.True(t, ok)
		assert.Equal(t, want, id)
	}
	_, ok := q.pop()
	assert.False(t, ok)
}

// TestSegmentHint_WriteOrder (DD 2.2.3.3, DD 2.7.2): the hint is written to
// seg_<id>.hint.tmp, synced before its rename to seg_<id>.hint, and the
// directory is synced after the rename.
func TestSegmentHint_WriteOrder(t *testing.T) {
	e, sim := openSim(t)
	require.NoError(t, e.Put([]byte("a"), []byte("1")))
	forceRoll(t, e)
	mark := len(sim.Log())
	writeSegmentHints(t, e)
	tmp, final := storage.SegmentHintTmpName(1), storage.SegmentHintName(1)
	assert.Equal(t, []string{
		"create " + tmp,
		"write " + tmp,
		"sync " + tmp,
		"close " + tmp,
		"rename " + tmp + " " + final,
		"syncdir " + filepath.Base(testDir),
	}, sim.Log()[mark:])
}

// TestSegmentHint_StartupReadsHintsNotSegments (DD 2.4.3, DD 2.4.6,
// DD 2.2.3.1): with a trusted hint for every sealed segment, Open reads
// the hints and never those segments, and the KeyDir and counters equal
// the ones a full scan builds. Only the segment that was active, which has
// no hint, is queued.
func TestSegmentHint_StartupReadsHintsNotSegments(t *testing.T) {
	sim := simfs.New()
	opts := testOptions(limits{})
	h, hinted := hintedDir(t, sim, opts)
	checkReplayBothWays(t, sim, testDir, opts)
	files := dataFiles(t, sim, testDir)
	last, ok, err := storage.ParseFileName(files[len(files)-1])
	require.NoError(t, err)
	require.True(t, ok)

	e, atOpen, _ := reopenCounting(t, sim, opts)
	for _, id := range hinted {
		assert.Positive(t, atOpen[storage.SegmentHintName(id)], "seg %d: the hint was read", id)
		assert.Zero(t, atOpen[storage.SegmentName(id)], "seg %d: the segment was not read", id)
	}
	h.check(t, e)
	assert.Equal(t, []uint32{last.ID}, queued(e), "only the segment that was active gets queued")
}

// TestSegmentHint_OpenQueuesSegmentsWithoutHint (DD 2.2.3.1): Open queues
// every sealed segment without a hint, as in a directory written before
// DD v1.4; once they are written, the next Open queues only the segment
// that was active.
func TestSegmentHint_OpenQueuesSegmentsWithoutHint(t *testing.T) {
	sim := simfs.New()
	writeDataFile(t, sim, testDir, seg(1).String(), true, putRec("a", "1"), putRec("b", "1"))
	writeDataFile(t, sim, testDir, seg(2).String(), true, delRec("a"))
	writeDataFile(t, sim, testDir, seg(3).String(), true, putRec("b", "3"))

	e, err := Open(sim, testDir, testOptions(limits{}))
	require.NoError(t, err)
	assert.Equal(t, []uint32{1, 2, 3}, queued(e))
	writeSegmentHints(t, e)
	assert.Equal(t, segmentHintNames(1, 2, 3), segmentHintFiles(t, sim, testDir))
	require.NoError(t, e.Close())

	e = reopen(t, sim, sim, testDir, testOptions(limits{}))
	assert.Empty(t, queued(e), "reopen wrote the hint of seg 4")
	assert.Equal(t, segmentHintNames(1, 2, 3, 4), segmentHintFiles(t, sim, testDir))
	_, err = e.Get([]byte("a"))
	require.ErrorIs(t, err, ErrKeyNotFound)
	assertValue(t, e, "b", "3")
}

// hintedLastSegment leaves seg 1, with "a" and "b" and a trusted hint, as
// the last file in replay order: the create of seg 2 is lost, as after a
// power loss between a roll's create and its directory sync.
func hintedLastSegment(tb testing.TB, sim *simfs.SimFS) {
	tb.Helper()
	opts := testOptions(limits{})
	e, err := Open(sim, testDir, opts)
	require.NoError(tb, err)
	require.NoError(tb, e.Put([]byte("a"), []byte("1")))
	require.NoError(tb, e.Put([]byte("b"), []byte("2")))
	forceRoll(tb, e)
	writeSegmentHints(tb, e)
	require.NoError(tb, e.Close())
	require.NoError(tb, sim.Remove(filepath.Join(testDir, seg(2).String())))
	require.Equal(tb, segmentHintNames(1), segmentHintFiles(tb, sim, testDir))
}

// hintDataSize reads the DataFileSize field of seg_<id>.hint (DD 2.2.2:
// header offset 20, 8 bytes, little-endian).
func hintDataSize(tb testing.TB, sim *simfs.SimFS, id uint32) int64 {
	tb.Helper()
	const dataSizeOffset = 20
	raw := readFile(tb, sim, filepath.Join(testDir, storage.SegmentHintName(id)))
	require.GreaterOrEqual(tb, len(raw), storage.HintHeaderSize)
	return int64(binary.LittleEndian.Uint64(raw[dataSizeOffset:]))
}

// TestSegmentHint_LastSegmentScanned (DD 2.2.3.6, DD 2.4.6): the hint of
// the segment last in replay order is never used, because the torn-tail
// rule needs its bytes; it stays on disk, and the next Open, for which the
// segment is no longer last, uses it.
func TestSegmentHint_LastSegmentScanned(t *testing.T) {
	sim := simfs.New()
	hintedLastSegment(t, sim)
	opts := testOptions(limits{})

	e, atOpen, _ := reopenCounting(t, sim, opts)
	assert.Zero(t, atOpen[storage.SegmentHintName(1)], "the last segment's hint is not read")
	assert.Positive(t, atOpen[seg(1).String()], "the last segment is scanned")
	assert.Empty(t, queued(e), "seg 1 still has its hint")
	assert.Contains(t, segmentHintFiles(t, sim, testDir), storage.SegmentHintName(1))
	assertValue(t, e, "a", "1")
	require.NoError(t, e.Close())

	_, atOpen, _ = reopenCounting(t, sim, opts)
	assert.Positive(t, atOpen[storage.SegmentHintName(1)], "no longer last: the hint is read")
	assert.Zero(t, atOpen[seg(1).String()])
}

// TestSegmentHint_TornLastSegmentLosesItsHint (DD 2.4.4, DD 2.2.3.6): when
// the last segment's torn tail is cut, its hint no longer tiles it, so
// recovery removes the hint and queues the segment for a new one.
func TestSegmentHint_TornLastSegmentLosesItsHint(t *testing.T) {
	sim := simfs.New()
	hintedLastSegment(t, sim)
	good := fileSize(t, sim, testDir, seg(1).String())
	appendBytes(t, sim, testDir, seg(1).String(), damageByRule(t, "short payload").bytes)

	e := reopen(t, sim, sim, testDir, testOptions(limits{}))
	assert.Equal(t, good, fileSize(t, sim, testDir, seg(1).String()), "the torn tail is cut")
	assertValue(t, e, "a", "1")
	assertValue(t, e, "b", "2")
	assert.Equal(t, segmentHintNames(1), segmentHintFiles(t, sim, testDir),
		"seg 1 got a hint for its new size, written by reopen's writer")
	assert.Equal(t, good, hintDataSize(t, sim, 1), "the new hint describes the cut segment")
}

// TestSegmentHint_RejectedHintFallsBackToScan (DD 2.4.6, DD 2.2.3.4): a
// segment hint that fails a trust rule is removed with a warning, the
// segment is scanned, and the writer is asked for a new hint.
func TestSegmentHint_RejectedHintFallsBackToScan(t *testing.T) {
	for _, d := range []struct {
		name   string
		damage func(t *testing.T, sim *simfs.SimFS, base string)
	}{
		{"flipped byte", func(t *testing.T, sim *simfs.SimFS, base string) {
			flipByte(t, sim, testDir, base, storage.HintHeaderSize+3)
		}},
		{"hint of another segment", func(t *testing.T, sim *simfs.SimFS, base string) {
			other := readFile(t, sim, filepath.Join(testDir, storage.SegmentHintName(2)))
			require.NoError(t, sim.Remove(filepath.Join(testDir, base)))
			writeRaw(t, sim, filepath.Join(testDir, base), other)
		}},
	} {
		t.Run(d.name, func(t *testing.T) {
			sim := simfs.New()
			opts := testOptions(limits{})
			h, hinted := hintedDir(t, sim, opts)
			require.GreaterOrEqual(t, len(hinted), 2)
			victim := storage.SegmentHintName(hinted[0])
			d.damage(t, sim, victim)

			opts.manualSegmentHints = true
			e, atOpen, _ := reopenCounting(t, sim, opts)
			assert.Positive(t, atOpen[storage.SegmentName(hinted[0])], "the segment is scanned instead")
			assert.NotContains(t, segmentHintFiles(t, sim, testDir), victim, "the rejected hint is removed")
			assert.Contains(t, queued(e), hinted[0], "the segment is queued for a new hint")
			h.check(t, e)
		})
	}
}

// TestSegmentHint_MergeDropsInputHints (DD 2.2.3.5, DD 2.5.6): a merge
// deletes the hints of its inputs with them; segments outside the window
// keep theirs. The segment a full merge's roll sealed is merged before
// its hint is written, so the writer writes nothing for it.
func TestSegmentHint_MergeDropsInputHints(t *testing.T) {
	t.Run("full merge", func(t *testing.T) {
		sim := simfs.New()
		opts := testOptions(limits{})
		h, _ := hintedDir(t, sim, opts)
		e := reopen(t, sim, sim, testDir, opts)
		require.NoError(t, e.Compact(context.Background()))
		writeSegmentHints(t, e)
		assert.Empty(t, segmentHintFiles(t, sim, testDir), "every input went with its hint")
		require.NoError(t, e.Close())
		e = reopen(t, sim, sim, testDir, opts)
		h.check(t, e)
	})
	t.Run("middle step", func(t *testing.T) {
		sim := simfs.New()
		opts := testOptions(limits{})
		h, _ := hintedDir(t, sim, opts)
		e := reopen(t, sim, sim, testDir, opts)
		forceRoll(t, e)
		writeSegmentHints(t, e)
		window := innerWindowIDs(t, e)
		before := segmentHintFiles(t, sim, testDir)
		compactWindow(t, e, window...)
		want := slices.DeleteFunc(before, func(n string) bool {
			return slices.Contains(segmentHintNames(window...), n)
		})
		assert.Equal(t, want, segmentHintFiles(t, sim, testDir), "only the window's hints are gone")
		require.NoError(t, e.Close())
		e = reopen(t, sim, sim, testDir, opts)
		h.check(t, e)
	})
}

// TestSegmentHint_IgnoreHintsKeepsThem: with ignoreHints recovery scans
// every segment, leaves segment hints alone and queues nothing it has a
// hint for (DD 3.4 property 7 relies on it).
func TestSegmentHint_IgnoreHintsKeepsThem(t *testing.T) {
	sim := simfs.New()
	opts := testOptions(limits{})
	_, hinted := hintedDir(t, sim, opts)
	opts.ignoreHints = true
	e, atOpen, _ := reopenCounting(t, sim, opts)
	for _, id := range hinted {
		assert.Positive(t, atOpen[storage.SegmentName(id)], "seg %d is scanned", id)
		assert.NotContains(t, queued(e), id)
	}
	assert.Equal(t, segmentHintNames(hinted...), segmentHintFiles(t, sim, testDir))
}

// TestSegmentHint_ReadOnlyWritesNothing (DD 2.2.3.4): while the engine is
// read-only the writer writes nothing.
func TestSegmentHint_ReadOnlyWritesNothing(t *testing.T) {
	e, sim := openSim(t)
	require.NoError(t, e.Put([]byte("a"), []byte("1")))
	forceRoll(t, e)
	require.Error(t, e.store.ExhaustIDs())
	mark := len(sim.Log())
	writeSegmentHints(t, e)
	assert.Empty(t, sim.Log()[mark:])
	assert.Empty(t, segmentHintFiles(t, sim, testDir))
}

// hintCreateHook calls block before the create of the next segment hint
// .tmp, letting every other create through.
func hintCreateHook(sim *simfs.SimFS, block func()) {
	var hook func(name string)
	hook = func(name string) {
		if !strings.HasSuffix(name, ".hint.tmp") {
			sim.OnNext(simfs.OpCreate, hook)
			return
		}
		block()
	}
	sim.OnNext(simfs.OpCreate, hook)
}

// TestSegmentHint_BackgroundWriterNeverBlocksWrites (DD 2.2.3.1,
// ARCHITECTURE §6): the writer runs on its own goroutine, takes neither the
// writer lock nor KeyDir.mu, so Put, Delete and Get finish while it is held
// in the middle of a hint; released, it writes the hint.
func TestSegmentHint_BackgroundWriterNeverBlocksWrites(t *testing.T) {
	sim := simfs.New()
	opts := testOptions(limits{})
	opts.manualSegmentHints = false
	tried := make(chan struct{}, 8)
	opts.hooks.afterSegmentHint = func() { tried <- struct{}{} }
	e := openTest(t, sim, opts)

	inWriter, release := make(chan struct{}), make(chan struct{})
	hintCreateHook(sim, func() {
		close(inWriter)
		<-release
	})
	require.NoError(t, e.Put([]byte("a"), []byte("1")))
	forceRoll(t, e)
	<-inWriter
	require.NoError(t, e.Put([]byte("b"), []byte("2")))
	require.NoError(t, e.Delete([]byte("a")))
	assertValue(t, e, "b", "2")
	close(release)
	<-tried
	assert.Equal(t, segmentHintNames(1), segmentHintFiles(t, sim, testDir))
}

// TestSegmentHint_CloseStopsTheWriter (DD 2.2.3.1, ARCHITECTURE §5.7):
// Close cancels the background writer and waits for it: once Close
// returns, the writer touches no file, the directory holds no .hint.tmp,
// and the next Open queues every sealed segment left without a hint.
func TestSegmentHint_CloseStopsTheWriter(t *testing.T) {
	sim := simfs.New()
	buildCompactable(t, sim, testOptions(limits{}))
	opts := testOptions(limits{})
	opts.manualSegmentHints = false
	inWriter, release := make(chan struct{}), make(chan struct{})
	hintCreateHook(sim, func() {
		close(inWriter)
		<-release
	})
	e, err := Open(sim, testDir, opts)
	require.NoError(t, err)
	<-inWriter

	closed := make(chan error)
	go func() { closed <- e.Close() }()
	close(release)
	require.NoError(t, <-closed)
	for _, name := range mustList(t, sim, testDir) {
		assert.False(t, strings.HasSuffix(name, ".hint.tmp"), "%s left behind by Close", name)
	}

	opts.manualSegmentHints = true
	e = reopen(t, sim, sim, testDir, opts)
	assert.Empty(t, queued(e), "reopen wrote every missing hint")
	assert.Equal(t, segmentHintNames(sealedSegmentIDs(e)...), segmentHintFiles(t, sim, testDir))
}

// TestSegmentHint_OnOSFS: segment hints written and trusted on the real
// disk, by the background writer.
func TestSegmentHint_OnOSFS(t *testing.T) {
	fsys := vfs.OSFS{}
	dir := filepath.Join(t.TempDir(), "data")
	opts := testOptions(limits{})
	opts.manualSegmentHints = false
	tried := make(chan struct{}, 64)
	opts.hooks.afterSegmentHint = func() { tried <- struct{}{} }
	e, err := Open(fsys, dir, opts)
	require.NoError(t, err)
	h := newHistory()
	h.put(t, e, "a", "1")
	forceRoll(t, e)
	h.put(t, e, "b", "2")
	h.del(t, e, "a")
	forceRoll(t, e)
	<-tried
	<-tried
	require.NoError(t, e.Close())
	assert.Equal(t, segmentHintNames(1, 2), segmentHintFiles(t, fsys, dir))

	opts.manualSegmentHints = true
	e = reopen(t, fsys, nil, dir, opts)
	h.check(t, e)
}
