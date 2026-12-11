package storage

import (
	"io"
	"math"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/vfs"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// requireDamaged checks every write fails with ErrStoreDamaged and touches
// no file (DD 2.3.1.7, DD 2.7.3).
func requireDamaged(tb testing.TB, s *Store, ffs *simfs.SimFS) {
	tb.Helper()
	mark := len(ffs.Log())
	_, _, err := s.Append(testFrame(tb, "late", 1))
	require.ErrorIs(tb, err, ErrStoreDamaged)
	require.ErrorIs(tb, s.SyncActive(), ErrStoreDamaged)
	require.ErrorIs(tb, s.Roll(1000), ErrStoreDamaged)
	assert.Empty(tb, opsSince(ffs, mark), "a damaged store neither writes nor retries an fsync")
}

// requireReadable checks that frame is still served at (id, off).
func requireReadable(tb testing.TB, s *Store, id uint32, off int64, frame []byte) {
	tb.Helper()
	got, err := s.ReadAt(id, off, int64(len(frame)))
	require.NoError(tb, err)
	assert.Equal(tb, frame, got)
}

func TestFault_StoreAppend_FailedWriteIsTruncatedAway(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		err     error // nil: a short count with no error
		partial int   // bytes the failed write applies
		wantErr error
	}{
		{"write fails before any byte", errInjected, 0, errInjected},
		{"torn write on a full disk", vfs.ErrNoSpace, 7, vfs.ErrNoSpace},
		{"short write without an error", nil, 7, io.ErrShortWrite},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, ffs, dir := newTestStore(t)
			require.NoError(t, s.CreateActive(1))
			good := testFrame(t, "good", 20)
			appendFrame(t, s, good, 1)
			end := int64(len(good))

			ffs.FailNthPartial(simfs.OpWrite, 1, tc.err, tc.partial)
			mark := len(ffs.Log())
			_, _, err := s.Append(testFrame(t, "lost", 30))
			require.ErrorIs(t, err, tc.wantErr)
			assert.NotErrorIs(t, err, ErrStoreDamaged)
			wantOps := []string{"truncate " + SegmentName(1)}
			if tc.partial > 0 { // the log records a write only if bytes landed
				wantOps = append([]string{"write " + SegmentName(1)}, wantOps...)
			}
			assert.Equal(t, wantOps, opsSince(ffs, mark))
			assert.Equal(t, end, diskSize(t, ffs, segPath(dir, 1)), "torn bytes are gone from disk")
			_, size, _ := s.Active()
			assert.Equal(t, end, size)

			// Still writable; the next record lands where the failed one would.
			next := testFrame(t, "next", 10)
			assert.Equal(t, end, appendFrame(t, s, next, 1))
			requireReadable(t, s, 1, 0, good)
			requireReadable(t, s, 1, end, next)
		})
	}
}

func TestFault_StoreAppend_FailedTruncateDamagesStore(t *testing.T) {
	t.Parallel()
	s, ffs, dir := newTestStore(t)
	require.NoError(t, s.CreateActive(1))
	good := testFrame(t, "good", 20)
	appendFrame(t, s, good, 1)

	ffs.FailNthPartial(simfs.OpWrite, 1, errInjected, 5)
	ffs.FailNth(simfs.OpTruncate, 1, errInjected)
	_, _, err := s.Append(testFrame(t, "torn", 30))
	require.ErrorIs(t, err, errInjected)
	require.ErrorIs(t, err, ErrStoreDamaged)

	requireDamaged(t, s, ffs)
	assert.Equal(t, []string{SegmentName(1)}, listDir(t, ffs, dir))
	_, size, _ := s.Active()
	assert.Equal(t, int64(len(good)), size, "the torn tail is never exposed to readers")
	requireReadable(t, s, 1, 0, good)

	mark := len(ffs.Log())
	require.NoError(t, s.Close())
	assert.Equal(t, []string{"close " + SegmentName(1)}, opsSince(ffs, mark), "Close does not sync a damaged segment")
}

func TestFault_StoreSyncActive_FailedSyncDamagesStore(t *testing.T) {
	t.Parallel()
	s, ffs, _ := newTestStore(t)
	require.NoError(t, s.CreateActive(1))
	good := testFrame(t, "good", 20)
	appendFrame(t, s, good, 1)

	ffs.FailNth(simfs.OpSync, 1, errInjected)
	err := s.SyncActive()
	require.ErrorIs(t, err, errInjected)
	require.ErrorIs(t, err, ErrStoreDamaged)

	requireDamaged(t, s, ffs)
	requireReadable(t, s, 1, 0, good)
	mark := len(ffs.Log())
	require.NoError(t, s.Close())
	assert.NotContains(t, opsSince(ffs, mark), "sync "+SegmentName(1), "an fsync error is never retried")
}

// TestFault_StoreSyncActive_SegmentSealedAndDroppedMidSync: SyncActive picks
// segment 1, then Roll seals (syncs) it and Drop closes it before the fsync.
// The late fsync fails but must not damage the Store: Roll already synced it.
func TestFault_StoreSyncActive_SegmentSealedAndDroppedMidSync(t *testing.T) {
	t.Parallel()
	s, ffs, _ := newTestStore(t)
	require.NoError(t, s.CreateActive(1))
	appendFrame(t, s, testFrame(t, "old", 5), 1)

	ffs.OnNext(simfs.OpSync, func(name string) {
		assert.Equal(t, SegmentName(1), filepath.Base(name))
		assert.NoError(t, s.Roll(2))
		assert.NoError(t, s.Drop([]uint32{1}))
	})
	require.NoError(t, s.SyncActive())

	frame := testFrame(t, "new", 5)
	appendFrame(t, s, frame, 2)
	requireReadable(t, s, 2, 0, frame)
	require.NoError(t, s.SyncActive(), "the store is not damaged")
}

func TestFault_StoreRoll(t *testing.T) {
	t.Parallel()

	t.Run("sync of the sealing segment fails", func(t *testing.T) {
		t.Parallel()
		s, ffs, dir := newTestStore(t)
		require.NoError(t, s.CreateActive(1))
		ffs.FailNth(simfs.OpSync, 1, errInjected)

		err := s.Roll(2)
		require.ErrorIs(t, err, errInjected)
		require.ErrorIs(t, err, ErrStoreDamaged)
		id, _, _ := s.Active()
		assert.Equal(t, uint32(1), id)
		assert.Equal(t, []string{SegmentName(1)}, listDir(t, ffs, dir), "no next segment after a failed seal")
		requireDamaged(t, s, ffs)
	})

	t.Run("create of the next segment fails", func(t *testing.T) {
		t.Parallel()
		s, ffs, _ := newTestStore(t)
		require.NoError(t, s.CreateActive(1))
		ffs.FailNth(simfs.OpCreate, 1, errInjected)

		require.ErrorIs(t, s.Roll(2), errInjected)
		id, _, _ := s.Active()
		assert.Equal(t, uint32(1), id, "the synced segment stays active")
		frame := testFrame(t, "still", 3)
		appendFrame(t, s, frame, 1)
		require.NoError(t, s.Roll(2), "a later roll succeeds")
		requireReadable(t, s, 1, 0, frame)
	})

	// ARCHITECTURE §6: writeMu makes a second Roll during the seal fail
	// with ErrConcurrentWrite before it touches anything, so the first Roll
	// is never raced out of its active segment.
	t.Run("a second roll during the seal is refused", func(t *testing.T) {
		t.Parallel()
		s, ffs, dir := newTestStore(t)
		require.NoError(t, s.CreateActive(1))
		ffs.OnNext(simfs.OpSync, func(string) { assert.ErrorIs(t, s.Roll(3), ErrConcurrentWrite) })

		require.NoError(t, s.Roll(2))
		id, _, _ := s.Active()
		assert.Equal(t, uint32(2), id)
		assert.Equal(t, []string{SegmentName(1), SegmentName(2)}, listDir(t, ffs, dir), "the refused roll created nothing")
		assert.True(t, s.Writable())
	})

	// DD 2.1, Storage item 7: no ID above math.MaxUint32, so the Store
	// refuses writes and the segment stays active and readable.
	t.Run("no file ID is left", func(t *testing.T) {
		t.Parallel()
		s, ffs, dir := newTestStore(t)
		require.NoError(t, s.CreateActive(math.MaxUint32))
		frame := testFrame(t, "last", 3)
		appendFrame(t, s, frame, math.MaxUint32)

		err := s.Roll(0) // the caller's next ID wrapped; Roll checks the active ID first
		require.ErrorIs(t, err, ErrIDsExhausted)
		require.ErrorIs(t, err, ErrStoreDamaged)
		assert.False(t, s.Writable())
		assert.Equal(t, []string{SegmentName(math.MaxUint32)}, listDir(t, ffs, dir))
		requireReadable(t, s, math.MaxUint32, 0, frame)
		requireDamaged(t, s, ffs)
	})

	t.Run("directory sync fails", func(t *testing.T) {
		t.Parallel()
		s, ffs, _ := newTestStore(t)
		require.NoError(t, s.CreateActive(1))
		ffs.FailNth(simfs.OpSyncDir, 1, errInjected)

		err := s.Roll(2)
		require.ErrorIs(t, err, errInjected)
		require.ErrorIs(t, err, ErrStoreDamaged)
		id, _, _ := s.Active()
		assert.Equal(t, uint32(2), id, "the new segment is installed so Close releases it")
		requireDamaged(t, s, ffs)
	})
}

func TestFault_StoreCreateActive(t *testing.T) {
	t.Parallel()

	t.Run("create fails", func(t *testing.T) {
		t.Parallel()
		s, ffs, _ := newTestStore(t)
		ffs.FailNth(simfs.OpCreate, 1, errInjected)
		require.ErrorIs(t, s.CreateActive(1), errInjected)
		_, _, ok := s.Active()
		assert.False(t, ok)
		require.NoError(t, s.CreateActive(1), "nothing was left behind, so a retry works")
	})

	t.Run("directory sync fails", func(t *testing.T) {
		t.Parallel()
		s, ffs, _ := newTestStore(t)
		ffs.FailNth(simfs.OpSyncDir, 1, errInjected)
		err := s.CreateActive(1)
		require.ErrorIs(t, err, errInjected)
		require.ErrorIs(t, err, ErrStoreDamaged)
		requireDamaged(t, s, ffs)
	})

	t.Run("a higher file joins the set during create", func(t *testing.T) {
		t.Parallel()
		s, ffs, dir := newTestStore(t)
		ffs.OnNext(simfs.OpCreate, func(string) {
			f, err := ffs.Create(segPath(dir, 9))
			if assert.NoError(t, err) && assert.NoError(t, f.Close()) {
				assert.NoError(t, s.Register(FileName{Kind: KindSegment, ID: 9}))
			}
		})
		require.ErrorIs(t, s.CreateActive(1), ErrSegmentOrder)
		assert.Equal(t, []string{SegmentName(9)}, listDir(t, ffs, dir), "the refused file is deleted")
		_, _, ok := s.Active()
		assert.False(t, ok)
	})
}

func TestFault_StoreRegister(t *testing.T) {
	t.Parallel()
	// newWithFile returns a store whose dir holds seg_<id>.data with one frame.
	newWithFile := func(t *testing.T, id uint32) (*Store, *simfs.SimFS, []byte) {
		t.Helper()
		s, ffs, dir := newTestStore(t)
		frame := testFrame(t, "old", 8)
		writeSealedFile(t, ffs, dir, id, frame)
		return s, ffs, frame
	}

	t.Run("open fails", func(t *testing.T) {
		t.Parallel()
		s, ffs, frame := newWithFile(t, 3)
		ffs.FailNth(simfs.OpOpen, 1, errInjected)
		require.ErrorIs(t, s.Register(FileName{Kind: KindSegment, ID: 3}), errInjected)
		_, err := s.ReadAt(3, 0, int64(len(frame)))
		require.ErrorIs(t, err, ErrFileNotFound)
	})

	t.Run("size fails", func(t *testing.T) {
		t.Parallel()
		s, ffs, frame := newWithFile(t, 3)
		ffs.FailNth(simfs.OpSize, 1, errInjected)
		mark := len(ffs.Log())
		require.ErrorIs(t, s.Register(FileName{Kind: KindSegment, ID: 3}), errInjected)
		assert.Contains(t, opsSince(ffs, mark), "close "+SegmentName(3), "the handle is released")
		_, err := s.ReadAt(3, 0, int64(len(frame)))
		require.ErrorIs(t, err, ErrFileNotFound)
		require.NoError(t, s.Register(FileName{Kind: KindSegment, ID: 3}))
		requireReadable(t, s, 3, 0, frame)
	})

	// DD 2.7.2: a file is sealed only after a successful fsync. A failed
	// one is fatal for writes and leaves the file out of the set.
	t.Run("sync fails", func(t *testing.T) {
		t.Parallel()
		s, ffs, frame := newWithFile(t, 3)
		require.NoError(t, s.CreateActive(4))
		ffs.FailNth(simfs.OpSync, 1, errInjected)
		mark := len(ffs.Log())
		err := s.Register(FileName{Kind: KindSegment, ID: 3})
		require.ErrorIs(t, err, errInjected)
		require.ErrorIs(t, err, ErrStoreDamaged)
		assert.Contains(t, opsSince(ffs, mark), "close "+SegmentName(3), "the handle is released")
		_, err = s.ReadAt(3, 0, int64(len(frame)))
		require.ErrorIs(t, err, ErrFileNotFound)
		requireDamaged(t, s, ffs)
	})

	t.Run("a lower active segment appears during open", func(t *testing.T) {
		t.Parallel()
		s, ffs, frame := newWithFile(t, 3)
		ffs.OnNext(simfs.OpOpen, func(string) { assert.NoError(t, s.CreateActive(1)) })
		mark := len(ffs.Log())
		require.ErrorIs(t, s.Register(FileName{Kind: KindSegment, ID: 3}), ErrSegmentOrder)
		assert.Contains(t, opsSince(ffs, mark), "close "+SegmentName(3))
		_, err := s.ReadAt(3, 0, int64(len(frame)))
		require.ErrorIs(t, err, ErrFileNotFound)
	})
}

func TestFault_StoreDrop(t *testing.T) {
	t.Parallel()

	t.Run("remove fails", func(t *testing.T) {
		t.Parallel()
		s, ffs, dir, frames := buildSealed(t, 2)
		// Each dropped file loses its hint first (DD 2.2.3.5); seg 1 has
		// none, so its data file is the second Remove.
		ffs.FailNth(simfs.OpRemove, 2, errInjected)
		mark := len(ffs.Log())
		require.ErrorIs(t, s.Drop([]uint32{1, 2}), errInjected)
		ops := opsSince(ffs, mark)
		require.NotEmpty(t, ops)
		assert.Equal(t, "syncdir "+filepath.Base(dir), ops[len(ops)-1], "the directory is synced anyway")
		for _, id := range []uint32{1, 2} {
			_, err := s.ReadAt(id, 0, int64(len(frames[id-1])))
			require.ErrorIs(t, err, ErrFileNotFound, "file %d left the set", id)
		}
		assert.Equal(t, []string{SegmentName(1), SegmentName(3)}, listDir(t, ffs, dir), "the other file is removed")
		appendFrame(t, s, testFrame(t, "ok", 1), 3)
	})

	t.Run("close fails", func(t *testing.T) {
		t.Parallel()
		s, ffs, dir, frames := buildSealed(t, 1)
		ffs.FailNth(simfs.OpClose, 1, errInjected)
		require.ErrorIs(t, s.Drop([]uint32{1}), errInjected)
		_, err := s.ReadAt(1, 0, int64(len(frames[0])))
		require.ErrorIs(t, err, ErrFileNotFound)
		assert.Equal(t, []string{SegmentName(2)}, listDir(t, ffs, dir), "the file is still deleted")
	})

	t.Run("directory sync fails", func(t *testing.T) {
		t.Parallel()
		s, ffs, _, _ := buildSealed(t, 1)
		ffs.FailNth(simfs.OpSyncDir, 1, errInjected)
		err := s.Drop([]uint32{1})
		require.ErrorIs(t, err, errInjected)
		require.ErrorIs(t, err, ErrStoreDamaged)
		requireDamaged(t, s, ffs)
	})
}

func TestFault_StoreClose(t *testing.T) {
	t.Parallel()

	t.Run("sync of the active segment fails", func(t *testing.T) {
		t.Parallel()
		s, ffs, _, _ := buildSealed(t, 1)
		ffs.FailNth(simfs.OpSync, 1, errInjected)
		mark := len(ffs.Log())
		err := s.Close()
		require.ErrorIs(t, err, errInjected)
		require.ErrorIs(t, err, ErrStoreDamaged)
		ops := opsSince(ffs, mark)
		assert.True(t, slices.Contains(ops, "close "+SegmentName(1)) && slices.Contains(ops, "close "+SegmentName(2)),
			"every file is closed anyway: %v", ops)
		require.NoError(t, s.Close())
	})

	t.Run("closing one file fails", func(t *testing.T) {
		t.Parallel()
		s, ffs, _, _ := buildSealed(t, 1)
		ffs.FailNth(simfs.OpClose, 1, errInjected)
		mark := len(ffs.Log())
		require.ErrorIs(t, s.Close(), errInjected)
		assert.Contains(t, opsSince(ffs, mark), "close "+SegmentName(2), "the remaining files are closed")
		require.NoError(t, s.Close())
	})
}

func TestFault_StoreReadAt(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		err     error // nil: a short count with no error
		partial int   // bytes the failed read returns
		wantErr []error
		corrupt bool
	}{
		{"read error", errInjected, 0, []error{errInjected}, false},
		{"short read without an error", nil, 3, []error{ErrCorrupt, io.ErrUnexpectedEOF}, true},
		{"short read with EOF", io.EOF, 3, []error{ErrCorrupt, io.ErrUnexpectedEOF}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, ffs, _ := newTestStore(t)
			require.NoError(t, s.CreateActive(1))
			frame := testFrame(t, "key", 20)
			appendFrame(t, s, frame, 1)

			ffs.FailNthPartial(simfs.OpReadAt, 1, tc.err, tc.partial)
			got, err := s.ReadAt(1, 0, int64(len(frame)))
			for _, want := range tc.wantErr {
				require.ErrorIs(t, err, want)
			}
			assert.Nil(t, got)
			if !tc.corrupt {
				assert.NotErrorIs(t, err, ErrCorrupt, "an I/O error is not corruption")
			}
			requireReadable(t, s, 1, 0, frame)
			appendFrame(t, s, testFrame(t, "more", 1), 1)
		})
	}
}
