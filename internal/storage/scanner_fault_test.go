package storage

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/vfs"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// writeSegment writes recs to seg_1.data via a Store and returns offsets and size.
func writeSegment(tb testing.TB, fsys vfs.FS, dir string, recs []Record) ([]int64, int64) {
	tb.Helper()
	s := NewStore(fsys, dir)
	require.NoError(tb, s.CreateActive(1))
	var offs []int64
	for _, r := range recs {
		frame, err := Encode(r)
		require.NoError(tb, err)
		offs = append(offs, appendFrame(tb, s, frame, 1))
	}
	_, size, ok := s.Active()
	require.True(tb, ok)
	require.NoError(tb, s.Close())
	return offs, size
}

// TestFault_Scanner_ReadError: an I/O error is never reported as corruption,
// so recovery fails Open instead of truncating good data.
func TestFault_Scanner_ReadError(t *testing.T) {
	t.Parallel()
	recs := sampleRecords()
	// partial is how many bytes the failing read delivers before its error.
	for _, partial := range []int{0, 5, HeaderSize} {
		t.Run(fmt.Sprintf("partial=%d", partial), func(t *testing.T) {
			t.Parallel()
			ffs, dir := newSimDir(t)
			offs, size := writeSegment(t, ffs, dir, recs)

			f, err := ffs.Open(segPath(dir, 1))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, f.Close()) })

			// The first read (record 0's header) fails. Even a full header
			// isn't trusted, since the error wasn't io.EOF.
			sc := NewScanner(f, size, ScanOptions{ChunkSize: HeaderSize})
			ffs.FailNthPartial(simfs.OpReadAt, 1, errInjected, partial)
			got, err := scanAll(t, sc)

			assert.Empty(t, got)
			var se *ScanError
			require.ErrorAs(t, err, &se)
			assert.Equal(t, offs[0], se.Offset)
			require.ErrorIs(t, err, errInjected)
			assert.NotErrorIs(t, err, ErrCorrupt, "an I/O error is not corruption")
			assert.False(t, sc.Next(), "Next after a failure")
		})
	}
}

// TestFault_Scanner_ReadErrorMidFile: stop offset is the end of the last
// yielded record.
func TestFault_Scanner_ReadErrorMidFile(t *testing.T) {
	t.Parallel()
	recs := sampleRecords()
	ffs, dir := newSimDir(t)
	offs, size := writeSegment(t, ffs, dir, recs)

	f, err := ffs.Open(segPath(dir, 1))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.Close()) })

	// With one-byte chunks every header and every frame is its own read.
	sc := NewScanner(f, size, ScanOptions{ChunkSize: 1})
	require.True(t, sc.Next())
	require.True(t, sc.Next())
	ffs.FailNth(simfs.OpReadAt, 1, errInjected)
	require.False(t, sc.Next())

	var se *ScanError
	require.ErrorAs(t, sc.Err(), &se)
	assert.Equal(t, offs[2], se.Offset)
	assert.Equal(t, offs[2], sc.Offset())
	require.ErrorIs(t, sc.Err(), errInjected)
	assert.NotErrorIs(t, sc.Err(), ErrCorrupt)
}
