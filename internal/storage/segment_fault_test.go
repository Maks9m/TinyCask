package storage

import (
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/vfs"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// errInjectedClose is a second fault, to check both errors reach the chain.
var errInjectedClose = errors.New("injected close fault")

// writeSealedFile writes seg_<id>.data directly, as an earlier run would.
func writeSealedFile(tb testing.TB, fsys vfs.FS, dir string, id uint32, frame []byte) {
	tb.Helper()
	f, err := fsys.Create(segPath(dir, id))
	require.NoError(tb, err)
	_, err = f.Write(frame)
	require.NoError(tb, err)
	require.NoError(tb, f.Close())
}

// TestFault_StoreAppend_TornTailNeverVisible: a torn prefix on disk is never
// exposed by ReadAt, Active or DiskBytes, before or after truncate, even if
// the truncate fails. ErrNoSpace stays in the chain next to ErrStoreDamaged.
func TestFault_StoreAppend_TornTailNeverVisible(t *testing.T) {
	t.Parallel()
	const torn = 7
	tests := []struct {
		name        string
		truncateErr error // nil: the truncate succeeds
	}{
		{"truncate succeeds", nil},
		{"truncate fails", errInjected},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, ffs, dir := newTestStore(t)
			require.NoError(t, s.CreateActive(1))
			good := testFrame(t, "good", 20)
			appendFrame(t, s, good, 1)
			end := int64(len(good))

			requireHidden := func(tb testing.TB) {
				tb.Helper()
				_, size, _ := s.Active()
				assert.Equal(tb, end, size)
				assert.Equal(tb, end, s.DiskBytes())
				got, err := s.ReadAt(1, end, torn)
				require.ErrorIs(tb, err, ErrCorrupt)
				require.ErrorIs(tb, err, io.ErrUnexpectedEOF)
				assert.Nil(tb, got)
				requireReadable(tb, s, 1, 0, good)
			}

			ffs.FailNthPartial(simfs.OpWrite, 1, vfs.ErrNoSpace, torn)
			if tc.truncateErr != nil {
				ffs.FailNth(simfs.OpTruncate, 1, tc.truncateErr)
			}
			truncated := false
			ffs.OnNext(simfs.OpTruncate, func(string) {
				truncated = true
				require.Equal(t, end+torn, diskSize(t, ffs, segPath(dir, 1)), "the torn prefix reached the disk")
				requireHidden(t)
			})

			_, _, err := s.Append(testFrame(t, "lost", 30))
			require.True(t, truncated, "a failed append is truncated away")
			require.ErrorIs(t, err, vfs.ErrNoSpace, "out-of-space stays in the chain")
			if tc.truncateErr == nil {
				assert.NotErrorIs(t, err, ErrStoreDamaged)
				assert.Equal(t, end, diskSize(t, ffs, segPath(dir, 1)))
				requireHidden(t)
				return
			}
			require.ErrorIs(t, err, errInjected)
			require.ErrorIs(t, err, ErrStoreDamaged)
			assert.Equal(t, end+torn, diskSize(t, ffs, segPath(dir, 1)), "the torn prefix stays until recovery")
			requireHidden(t)
			requireDamaged(t, s, ffs)
		})
	}
}

// TestFault_StoreReadAt_FullReadWithEOF: a full read with io.EOF is served,
// not reported as corruption.
func TestFault_StoreReadAt_FullReadWithEOF(t *testing.T) {
	t.Parallel()
	s, ffs, _ := newTestStore(t)
	require.NoError(t, s.CreateActive(1))
	frame := testFrame(t, "key", 20)
	appendFrame(t, s, frame, 1)

	ffs.FailNthPartial(simfs.OpReadAt, 1, io.EOF, len(frame))
	got, err := s.ReadAt(1, 0, int64(len(frame)))
	require.NoError(t, err)
	assert.Equal(t, frame, got)
}

// TestFault_StoreCreateActive_DiscardCloseFails: if install refuses the file
// and its Close fails, it is still deleted (so a retry works) and both errors
// are returned.
func TestFault_StoreCreateActive_DiscardCloseFails(t *testing.T) {
	t.Parallel()
	s, ffs, dir := newTestStore(t)
	ffs.OnNext(simfs.OpCreate, func(string) {
		f, err := ffs.Create(segPath(dir, 9))
		if assert.NoError(t, err) && assert.NoError(t, f.Close()) {
			assert.NoError(t, s.Register(FileName{Kind: KindSegment, ID: 9}))
		}
		// Armed only now, so the close above does not take the fault.
		ffs.FailNth(simfs.OpClose, 1, errInjectedClose)
	})

	mark := len(ffs.Log())
	err := s.CreateActive(1)
	require.ErrorIs(t, err, ErrSegmentOrder)
	require.ErrorIs(t, err, errInjectedClose)
	assert.Contains(t, opsSince(ffs, mark), "remove "+SegmentName(1), "the refused file is removed anyway")
	assert.Equal(t, []string{SegmentName(9)}, listDir(t, ffs, dir))
	_, _, ok := s.Active()
	assert.False(t, ok)
	assert.NotErrorIs(t, s.SyncActive(), ErrStoreDamaged, "a refused create does not damage the store")
}

// TestFault_StoreCreateActive_DiscardRemoveFails: if install refuses the file
// and deleting it fails, the caller gets both errors, so it knows a stray
// empty segment may be left (recovery treats it as an empty file).
func TestFault_StoreCreateActive_DiscardRemoveFails(t *testing.T) {
	t.Parallel()
	s, ffs, dir := newTestStore(t)
	ffs.OnNext(simfs.OpCreate, func(string) {
		f, err := ffs.Create(segPath(dir, 9))
		if assert.NoError(t, err) && assert.NoError(t, f.Close()) {
			assert.NoError(t, s.Register(FileName{Kind: KindSegment, ID: 9}))
		}
		ffs.FailNth(simfs.OpRemove, 1, errInjected)
	})

	err := s.CreateActive(1)
	require.ErrorIs(t, err, ErrSegmentOrder)
	require.ErrorIs(t, err, errInjected, "the failed delete is reported")
	_, _, ok := s.Active()
	assert.False(t, ok)
}

// TestFault_StoreRegister_CloseFailsOnErrorPath: both errors are returned and
// the file stays out of the set.
func TestFault_StoreRegister_CloseFailsOnErrorPath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		arm     func(t *testing.T, s *Store, ffs *simfs.SimFS)
		wantErr error
		// retry says whether a second Register of the same file must work.
		retry bool
	}{
		{
			name:    "size fails",
			arm:     func(_ *testing.T, _ *Store, ffs *simfs.SimFS) { ffs.FailNth(simfs.OpSize, 1, errInjected) },
			wantErr: errInjected,
			retry:   true,
		},
		{
			name: "a lower active segment appears during open",
			arm: func(t *testing.T, s *Store, ffs *simfs.SimFS) {
				ffs.OnNext(simfs.OpOpen, func(string) { assert.NoError(t, s.CreateActive(1)) })
			},
			wantErr: ErrSegmentOrder,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, ffs, dir := newTestStore(t)
			frame := testFrame(t, "old", 8)
			writeSealedFile(t, ffs, dir, 3, frame)
			tc.arm(t, s, ffs)
			ffs.FailNth(simfs.OpClose, 1, errInjectedClose)

			err := s.Register(FileName{Kind: KindSegment, ID: 3})
			require.ErrorIs(t, err, tc.wantErr)
			require.ErrorIs(t, err, errInjectedClose, "the failed close is reported, not dropped")
			_, err = s.ReadAt(3, 0, int64(len(frame)))
			require.ErrorIs(t, err, ErrFileNotFound)
			assert.Equal(t, int64(0), s.DiskBytes()-activeSize(s))
			if tc.retry {
				require.NoError(t, s.Register(FileName{Kind: KindSegment, ID: 3}))
				requireReadable(t, s, 3, 0, frame)
			}
		})
	}
}

// activeSize returns the active segment's size, or 0 if there is none.
func activeSize(s *Store) int64 {
	_, size, _ := s.Active()
	return size
}
