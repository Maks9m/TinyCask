package storage

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Segment hint files through the Store (DD 2.2.3, ARCHITECTURE §3.2).

// readSegmentHint runs ReadHint on seg_<id>.hint against seg_<id>.data.
func readSegmentHint(tb testing.TB, fsys *simfs.SimFS, dir string, id uint32) ([]HintEntry, error) {
	tb.Helper()
	data := FileName{Kind: KindSegment, ID: id}
	f, err := fsys.Open(filepath.Join(dir, SegmentHintName(id)))
	require.NoError(tb, err)
	defer func() { require.NoError(tb, f.Close()) }()
	var got []HintEntry
	err = ReadHint(f, data, diskSize(tb, fsys, segPath(dir, id)), func(e HintEntry) error {
		e.Key = slices.Clone(e.Key)
		got = append(got, e)
		return nil
	})
	return got, err
}

// TestStore_SegmentHintDescribesTheSegment (DD 2.2.2, DD 2.2.3.2,
// DD 2.2.3.3, DD 2.7.2): the hint of a sealed segment holding a PUT and a
// tombstone has one entry per record, in file order, with the segment's ID
// as its interval, and passes every trust rule of DD 2.4.6. It is written
// to seg_<id>.hint.tmp, synced before its rename, and the directory is
// synced after it.
func TestStore_SegmentHintDescribesTheSegment(t *testing.T) {
	t.Parallel()
	s, fsys, dir := newTestStore(t)
	require.NoError(t, s.CreateActive(1))
	put := testFrame(t, "a", 3)
	del, err := Encode(Record{Timestamp: 7, Type: TypeDelete, Key: []byte("bb")})
	require.NoError(t, err)
	appendFrame(t, s, put, 1)
	delOff := appendFrame(t, s, del, 1)
	require.NoError(t, s.Roll(2))

	mark := len(fsys.Log())
	require.NoError(t, s.WriteSegmentHint(context.Background(), 1))
	tmp, final := SegmentHintTmpName(1), SegmentHintName(1)
	assert.Equal(t, []string{
		"create " + tmp,
		"write " + tmp,
		"sync " + tmp,
		"close " + tmp,
		"rename " + tmp + " " + final,
		"syncdir " + filepath.Base(dir),
	}, opsSince(fsys, mark))

	got, err := readSegmentHint(t, fsys, dir, 1)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, HintEntry{Key: []byte("a"), Timestamp: 1, Type: TypePut, ValueSize: 3, ValueOffset: ValueOffset(0, 1)}, got[0])
	assert.Equal(t, HintEntry{Key: []byte("bb"), Timestamp: 7, Type: TypeDelete, ValueOffset: ValueOffset(delOff, 2)}, got[1])
	assert.True(t, s.Writable())
}

// TestStore_SegmentHintOfAnEmptySegment: a sealed empty segment gets a
// hint with no entries, which still tiles it (DD 2.4.6).
func TestStore_SegmentHintOfAnEmptySegment(t *testing.T) {
	t.Parallel()
	s, fsys, dir := newTestStore(t)
	require.NoError(t, s.CreateActive(1))
	require.NoError(t, s.Roll(2))
	require.NoError(t, s.WriteSegmentHint(context.Background(), 1))
	got, err := readSegmentHint(t, fsys, dir, 1)
	require.NoError(t, err)
	assert.Empty(t, got)
}

// TestStore_SegmentHintRefusals (DD 2.2.3.1, DD 2.2.3.5): only a sealed
// segment still in the set gets a hint. The active segment, a compaction
// output, an unknown ID and a dropped segment get none, and no file is
// created.
func TestStore_SegmentHintRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		id    uint32
		setup func(t *testing.T, s *Store)
		want  error
	}{
		{"active segment", 3, func(*testing.T, *Store) {}, ErrSegmentOrder},
		{"unknown id", 9, func(*testing.T, *Store) {}, ErrFileNotFound},
		{"dropped segment", 1, func(t *testing.T, s *Store) { require.NoError(t, s.Drop([]uint32{1})) }, ErrFileNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s, fsys, _, _ := buildSealed(t, 2)
			c.setup(t, s)
			mark := len(fsys.Log())
			require.ErrorIs(t, s.WriteSegmentHint(context.Background(), c.id), c.want)
			assert.Empty(t, opsSince(fsys, mark))
		})
	}
	t.Run("compaction output", func(t *testing.T) {
		t.Parallel()
		s, fsys, _, _, _ := committedOutput(t)
		require.NoError(t, s.Register(testOutput()))
		mark := len(fsys.Log())
		require.ErrorIs(t, s.WriteSegmentHint(context.Background(), testOutput().ID), ErrFileNotFound)
		assert.Empty(t, opsSince(fsys, mark))
	})
}

// TestStore_SegmentHintOfADamagedSegment (DD 2.2.3.2): a record that fails
// its checks means no hint; the bytes are left to Get and the next Open.
func TestStore_SegmentHintOfADamagedSegment(t *testing.T) {
	t.Parallel()
	s, fsys, _ := newTestStore(t)
	require.NoError(t, s.CreateActive(1))
	appendFrame(t, s, testFrame(t, "a", 3), 1)
	bad := testFrame(t, "b", 3)
	bad[len(bad)-1] ^= 0xff // inside the value: the CRC no longer matches
	appendFrame(t, s, bad, 1)
	require.NoError(t, s.Roll(2))

	mark := len(fsys.Log())
	require.ErrorIs(t, s.WriteSegmentHint(context.Background(), 1), ErrCorrupt)
	assert.Empty(t, opsSince(fsys, mark), "no hint file is created")
	assert.True(t, s.Writable())
}

// TestStore_SegmentHintCanceled (DD 2.2.3.1): a canceled context writes
// nothing.
func TestStore_SegmentHintCanceled(t *testing.T) {
	t.Parallel()
	s, fsys, _, _ := buildSealed(t, 2)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	mark := len(fsys.Log())
	require.ErrorIs(t, s.WriteSegmentHint(ctx, 2), context.Canceled)
	assert.Empty(t, opsSince(fsys, mark))
}

// TestStore_SegmentHintOfAnEmptySegmentCanceled (DD 2.2.3.1, DD 3.5): an
// empty segment has no record at which the scan checks ctx, so the check
// after the scan is the one that stops it: a canceled context writes
// nothing.
func TestStore_SegmentHintOfAnEmptySegmentCanceled(t *testing.T) {
	t.Parallel()
	s, fsys, _ := newTestStore(t)
	require.NoError(t, s.CreateActive(1))
	require.NoError(t, s.Roll(2))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	mark := len(fsys.Log())
	require.ErrorIs(t, s.WriteSegmentHint(ctx, 1), context.Canceled)
	assert.Empty(t, opsSince(fsys, mark), "no hint file is created")
	assert.True(t, s.Writable())
}

// TestStore_SegmentHintDroppedWhileWritten (DD 2.2.3.5): if a merge drops
// the segment after its bytes were read, the finished hint is removed
// again, so it never outlives its data file.
func TestStore_SegmentHintDroppedWhileWritten(t *testing.T) {
	t.Parallel()
	s, fsys, dir, _ := buildSealed(t, 2)
	fsys.OnNext(simfs.OpCreate, func(string) { assert.NoError(t, s.Drop([]uint32{2})) })
	err := s.WriteSegmentHint(context.Background(), 2)
	require.ErrorIs(t, err, ErrFileNotFound)
	assert.Equal(t, []string{SegmentName(1), SegmentName(3)}, listDir(t, fsys, dir))
	assert.True(t, s.Writable())
}

// TestStore_DropRemovesSegmentHints (DD 2.2.3.5, DD 2.5.6): a dropped
// segment loses its hint with it; one without a hint is dropped as before.
func TestStore_DropRemovesSegmentHints(t *testing.T) {
	t.Parallel()
	s, fsys, dir, _ := buildSealed(t, 3)
	require.NoError(t, s.WriteSegmentHint(context.Background(), 1))
	require.NoError(t, s.WriteSegmentHint(context.Background(), 3))
	require.NoError(t, s.Drop([]uint32{1, 2}))
	assert.Equal(t, []string{SegmentName(3), SegmentHintName(3), SegmentName(4)}, listDir(t, fsys, dir))
}

// TestFault_SegmentHint (DD 2.2.3.4, DD 2.7.3): a failure of any call of
// the hint write leaves the data as it was and no .hint.tmp behind. A
// failed fsync of the hint or of the directory damages the Store; any
// other failure leaves it writable.
func TestFault_SegmentHint(t *testing.T) {
	t.Parallel()
	cases := []struct {
		op       simfs.Op
		damaged  bool
		wantHint bool // the rename happened before the failure
	}{
		{simfs.OpReadAt, false, false},
		{simfs.OpCreate, false, false},
		{simfs.OpWrite, false, false},
		{simfs.OpSync, true, false},
		{simfs.OpClose, false, false},
		{simfs.OpRename, false, false},
		{simfs.OpSyncDir, true, true},
	}
	for _, c := range cases {
		t.Run(string(c.op), func(t *testing.T) {
			t.Parallel()
			s, fsys, dir, frames := buildSealed(t, 2)
			fsys.FailNth(c.op, 1, errInjected)
			err := s.WriteSegmentHint(context.Background(), 2)
			require.ErrorIs(t, err, errInjected)
			assert.False(t, fsys.Disarm(c.op), "the fault fired")
			assert.Equal(t, !c.damaged, s.Writable())
			if c.damaged {
				require.ErrorIs(t, err, ErrStoreDamaged)
			}
			names := listDir(t, fsys, dir)
			assert.NotContains(t, names, SegmentHintTmpName(2), "no .hint.tmp is left behind")
			assert.Equal(t, c.wantHint, slices.Contains(names, SegmentHintName(2)), "hint present")
			for i, frame := range frames {
				requireReadable(t, s, uint32(i+1), 0, frame)
			}
		})
	}
	t.Run("short write", func(t *testing.T) {
		t.Parallel()
		s, fsys, dir, _ := buildSealed(t, 2)
		fsys.FailNthPartial(simfs.OpWrite, 1, nil, 5)
		require.Error(t, s.WriteSegmentHint(context.Background(), 2))
		assert.True(t, s.Writable())
		assert.NotContains(t, listDir(t, fsys, dir), SegmentHintTmpName(2))
	})
	t.Run("damaged store", func(t *testing.T) {
		t.Parallel()
		s, fsys, _, _ := buildSealed(t, 2)
		require.Error(t, s.ExhaustIDs())
		mark := len(fsys.Log())
		require.ErrorIs(t, s.WriteSegmentHint(context.Background(), 2), ErrStoreDamaged)
		assert.Empty(t, opsSince(fsys, mark), "a damaged store writes no hint")
	})
}

// TestFault_SegmentHintOrphanRemove (DD 2.2.3.5, DD 2.4.2): a merge drops
// the segment while its hint is written, and the removal of the finished
// hint then fails. The error is the remove's own (not ErrFileNotFound, which
// the engine treats as "dropped, nothing to do"), the Store stays writable,
// and the orphan hint is left for the next Open to delete.
func TestFault_SegmentHintOrphanRemove(t *testing.T) {
	t.Parallel()
	s, fsys, dir, _ := buildSealed(t, 2)
	fsys.OnNext(simfs.OpCreate, func(string) {
		assert.NoError(t, s.Drop([]uint32{2}))
		fsys.FailNth(simfs.OpRemove, 1, errInjected) // the orphan hint's remove
	})
	err := s.WriteSegmentHint(context.Background(), 2)
	require.ErrorIs(t, err, errInjected)
	assert.False(t, fsys.Disarm(simfs.OpRemove), "the fault fired")
	assert.True(t, s.Writable())
	names := listDir(t, fsys, dir)
	assert.Contains(t, names, SegmentHintName(2), "the orphan hint stays for recovery to delete")
	assert.NotContains(t, names, SegmentName(2))
	assert.NotContains(t, names, SegmentHintTmpName(2))
}

// TestFault_SegmentHintDiscard (DD 2.2.3.4, DD 2.7.3): two faults at once,
// the failure of a hint write and then a failed cleanup (Close of the
// handle, Remove of the .hint.tmp). Both errors are returned, the data is
// untouched, and the Store is damaged only by a failed fsync. A .hint.tmp
// that could not be removed stays for recovery to delete (DD 2.4.2).
func TestFault_SegmentHintDiscard(t *testing.T) {
	t.Parallel()
	errCleanup := errors.New("cleanup fault")
	cases := []struct {
		name     string
		first    simfs.Op // the write failure
		second   simfs.Op // the cleanup failure
		damaged  bool
		tmpStays bool
	}{
		{"write then close", simfs.OpWrite, simfs.OpClose, false, false},
		{"write then remove", simfs.OpWrite, simfs.OpRemove, false, true},
		{"sync then close", simfs.OpSync, simfs.OpClose, true, false},
		{"sync then remove", simfs.OpSync, simfs.OpRemove, true, true},
		{"close then remove", simfs.OpClose, simfs.OpRemove, false, true},
		{"rename then remove", simfs.OpRename, simfs.OpRemove, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s, fsys, dir, frames := buildSealed(t, 2)
			fsys.FailNth(c.first, 1, errInjected)
			fsys.FailNth(c.second, 1, errCleanup)
			err := s.WriteSegmentHint(context.Background(), 2)
			require.ErrorIs(t, err, errInjected)
			require.ErrorIs(t, err, errCleanup)
			assert.False(t, fsys.Disarm(c.first), "the first fault fired")
			assert.False(t, fsys.Disarm(c.second), "the cleanup fault fired")
			assert.Equal(t, !c.damaged, s.Writable())
			names := listDir(t, fsys, dir)
			assert.Equal(t, c.tmpStays, slices.Contains(names, SegmentHintTmpName(2)))
			assert.NotContains(t, names, SegmentHintName(2))
			for i, frame := range frames {
				requireReadable(t, s, uint32(i+1), 0, frame)
			}
		})
	}
}

// TestFault_DropSegmentHint (DD 2.2.3.5, DD 2.5.6): a failed remove of a
// dropped segment's hint is reported, but the drop goes on: the segment
// leaves the set and its file is deleted, and the stray hint is left for
// recovery (DD 2.4.2). A failed remove of the data file after its hint went
// is reported the same way.
func TestFault_DropSegmentHint(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		nthRemove int // Removes of Drop([1]): hint 1, then data 1
		want      []string
	}{
		{"hint remove fails", 1, []string{SegmentHintName(1), SegmentName(2), SegmentName(3)}},
		{"data remove fails after the hint went", 2, []string{SegmentName(1), SegmentName(2), SegmentName(3)}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s, fsys, dir, _ := buildSealed(t, 2)
			require.NoError(t, s.WriteSegmentHint(context.Background(), 1))
			fsys.FailNth(simfs.OpRemove, c.nthRemove, errInjected)
			err := s.Drop([]uint32{1})
			require.ErrorIs(t, err, errInjected)
			assert.False(t, fsys.Disarm(simfs.OpRemove), "the fault fired")
			assert.Equal(t, c.want, listDir(t, fsys, dir))
			assert.True(t, s.Writable(), "a failed remove does not damage the Store")
			require.ErrorIs(t, s.Drop([]uint32{1}), ErrFileNotFound, "seg 1 left the set")
		})
	}
}
