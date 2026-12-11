package storage

import (
	"errors"
	"io"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/vfs"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Store support for the compactor (ARCHITECTURE §5.5).

// newCompactStore returns a Store with sealed segments 1 and 2 (one record
// each) and active segment 4, leaving 3 free for a compaction output.
func newCompactStore(tb testing.TB) (*Store, *simfs.SimFS, string) {
	tb.Helper()
	s, fsys, dir := newTestStore(tb)
	require.NoError(tb, s.CreateActive(1))
	appendFrame(tb, s, testFrame(tb, "a", 3), 1)
	require.NoError(tb, s.Roll(2))
	appendFrame(tb, s, testFrame(tb, "b", 5), 2)
	require.NoError(tb, s.Roll(4))
	return s, fsys, dir
}

// testIv is the interval of newCompactStore's sealed files 1 and 2.
func testIv() Interval { return Interval{Lo: 1, Hi: 2} }

// testOutput is the compaction output of newCompactStore's sealed files:
// interval [1, 2], ID 3.
func testOutput() FileName { return CompactFile(testIv(), 3) }

func TestStore_CompactSealedIDsExcludesActive(t *testing.T) {
	s, _, _ := newCompactStore(t)
	assert.Equal(t, []uint32{1, 2}, s.SealedIDs())
	assert.Equal(t, []FileName{{Kind: KindSegment, ID: 1}, {Kind: KindSegment, ID: 2}}, s.SealedFiles())
}

// TestStore_CompactScannerReadsSealedFile: the scanner sees the file's
// records and refuses the active segment and unknown IDs.
func TestStore_CompactScannerReadsSealedFile(t *testing.T) {
	s, _, _ := newCompactStore(t)
	sc, size, err := s.NewFileScanner(2, ScanOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(len(testFrame(t, "b", 5))), size)
	require.True(t, sc.Next())
	assert.Equal(t, "b", string(sc.Record().Key))
	assert.False(t, sc.Next())
	require.NoError(t, sc.Err())

	_, _, err = s.NewFileScanner(4, ScanOptions{})
	require.ErrorIs(t, err, ErrSegmentOrder, "the active segment is not an input")
	_, _, err = s.NewFileScanner(9, ScanOptions{})
	require.ErrorIs(t, err, ErrFileNotFound)
}

// TestStore_CompactScannerStopsAfterDrop (DD 2.3.2.5): a scan racing Drop
// fails with ErrFileNotFound instead of reading a closed handle
// (ARCHITECTURE §6).
func TestStore_CompactScannerStopsAfterDrop(t *testing.T) {
	s, _, _ := newCompactStore(t)
	sc, _, err := s.NewFileScanner(1, ScanOptions{})
	require.NoError(t, err)
	require.NoError(t, s.Drop([]uint32{1}))
	assert.False(t, sc.Next())
	require.ErrorIs(t, sc.Err(), ErrFileNotFound)
}

// TestStore_CompactOutputCommitOrder (DD 2.5.3, DD 2.7.2): the output is
// synced before the rename, and the directory is synced after it.
func TestStore_CompactOutputCommitOrder(t *testing.T) {
	s, fsys, dir := newCompactStore(t)
	mark := len(fsys.Log())
	out, err := s.CreateCompactOutput(testOutput())
	require.NoError(t, err)
	off, err := out.Append(testFrame(t, "a", 3))
	require.NoError(t, err)
	assert.Zero(t, off)
	require.NoError(t, out.Commit())
	require.NoError(t, out.Abort(), "Abort after Commit keeps the output")

	tmpName, dataName := CompactTmpName(testIv(), 3), CompactName(testIv(), 3)
	assert.Equal(t, []string{
		"create " + tmpName,
		"write " + tmpName,
		"sync " + tmpName,
		"close " + tmpName,
		"rename " + tmpName + " " + dataName,
		"syncdir " + filepath.Base(dir),
	}, opsSince(fsys, mark))
	assert.Contains(t, listDir(t, fsys, dir), dataName)

	require.NoError(t, s.Register(out.Name()))
	// Until the window is dropped, the output [1, 2] sits between its two
	// inputs: ties on Lo are broken by Hi.
	assert.Equal(t, []uint32{1, 3, 2}, s.SealedIDs())
	require.NoError(t, s.Drop([]uint32{1, 2}))
	assert.Equal(t, []FileName{testOutput()}, s.SealedFiles())
}

func TestStore_CompactOutputRefusesBadIDs(t *testing.T) {
	s, _, _ := newCompactStore(t)
	for _, id := range []uint32{2, 4} {
		_, err := s.CreateCompactOutput(CompactFile(Interval{Lo: 1, Hi: 1}, id))
		require.ErrorIs(t, err, ErrSegmentOrder, "id %d is taken", id)
	}
	_, err := s.CreateCompactOutput(FileName{Kind: KindSegment, ID: 3})
	require.Error(t, err, "an output must be a compact_ name")
}

// newStoreWithOutputAboveActive merges segment 2 into compact output
// [2, 2] with ID 5 while segment 4 is active, as a step that does not roll
// does (DD 2.1, Storage item 8), and returns the output's name.
func newStoreWithOutputAboveActive(t *testing.T) (*Store, *simfs.SimFS, string, FileName) {
	t.Helper()
	s, fsys, dir := newCompactStore(t)
	name := CompactFile(Interval{Lo: 2, Hi: 2}, 5) // active segment is 4
	out, err := s.CreateCompactOutput(name)
	require.NoError(t, err)
	_, err = out.Append(testFrame(t, "b", 5))
	require.NoError(t, err)
	require.NoError(t, out.Commit())
	require.NoError(t, s.Register(name))
	require.NoError(t, s.Drop([]uint32{2}))
	return s, fsys, dir, name
}

// DD 2.1, Storage item 8: an output whose ID exceeds the active segment's is
// accepted and listed by its interval, before the active segment, which it
// does not change.
func TestStore_IntervalOutputAboveActiveIsListedByInterval(t *testing.T) {
	s, _, _, name := newStoreWithOutputAboveActive(t)
	assert.Equal(t, []FileName{{Kind: KindSegment, ID: 1}, name}, s.SealedFiles(),
		"replay order is by interval: [1, 1] then [2, 2], whatever the IDs")
	id, _, ok := s.Active()
	require.True(t, ok)
	assert.Equal(t, uint32(4), id, "registering an output does not change the active segment")
}

// DD 2.1, Storage item 8: after such an output, the next roll must still go
// above every ID in the set.
func TestStore_RollGoesAboveIntervalOutput(t *testing.T) {
	s, _, _, name := newStoreWithOutputAboveActive(t)
	require.ErrorIs(t, s.Roll(5), ErrSegmentOrder, "5 is taken by the output")
	require.NoError(t, s.Roll(6))
	assert.Equal(t, []FileName{{Kind: KindSegment, ID: 1}, name, {Kind: KindSegment, ID: 4}}, s.SealedFiles())
}

// DD 2.1, Storage item 8: a segment above the active one would be newer
// than it, so it stays refused, before any file is opened, even when an
// output above the active segment is registered.
func TestStore_SegmentAboveActiveRefusedBesideIntervalOutput(t *testing.T) {
	s, fsys, dir, _ := newStoreWithOutputAboveActive(t)
	require.ErrorIs(t, s.Register(FileName{Kind: KindSegment, ID: 9}), ErrSegmentOrder)
	assert.NotContains(t, listDir(t, fsys, dir), SegmentName(9))
}

// TestStore_ExhaustIDs (DD 2.1, Storage item 7): once the engine has no ID
// left, the Store refuses writes and says why; reads still work.
func TestStore_ExhaustIDs(t *testing.T) {
	s, _, _ := newCompactStore(t)
	err := s.ExhaustIDs()
	require.ErrorIs(t, err, ErrIDsExhausted)
	require.ErrorIs(t, err, ErrStoreDamaged)
	assert.False(t, s.Writable())
	_, _, err = s.Append(testFrame(t, "c", 1))
	require.ErrorIs(t, err, ErrStoreDamaged)
	_, err = s.ReadAt(1, 0, int64(len(testFrame(t, "a", 3))))
	require.NoError(t, err)
}

// TestFault_CompactOutput (DD 2.5.7): a failed Sync or SyncDir damages the
// Store; a failed write, close or rename does not, and Abort removes the
// .tmp unless the rename happened.
func TestFault_CompactOutput(t *testing.T) {
	cases := []struct {
		name        string
		op          simfs.Op
		n           int // which call of op fails, counted from CreateCompactOutput
		wantDamaged bool
		wantTmp     bool // compact_3.tmp remains after Abort
		wantData    bool // compact_3.data remains after Abort
	}{
		{"failed write", simfs.OpWrite, 1, false, false, false},
		{"failed sync", simfs.OpSync, 1, true, false, false},
		{"failed close", simfs.OpClose, 1, false, false, false},
		{"failed rename", simfs.OpRename, 1, false, false, false},
		{"failed dir sync", simfs.OpSyncDir, 1, true, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, fsys, dir := newCompactStore(t)
			out, err := s.CreateCompactOutput(testOutput())
			require.NoError(t, err)
			fsys.FailNth(c.op, c.n, errInjected)
			_, err = out.Append(testFrame(t, "a", 3))
			if err == nil {
				err = out.Commit()
			}
			require.ErrorIs(t, err, errInjected)
			assert.Equal(t, c.wantDamaged, !s.Writable(), "store damaged")
			require.NoError(t, out.Abort())
			require.NoError(t, out.Abort(), "Abort is idempotent")

			names := listDir(t, fsys, dir)
			assert.Equal(t, c.wantTmp, slices.Contains(names, CompactTmpName(testIv(), 3)), "tmp present")
			assert.Equal(t, c.wantData, slices.Contains(names, CompactName(testIv(), 3)), "data present")
		})
	}
}

// TestFault_CompactOutputNoSpace (DD 2.5.7): a full disk keeps
// vfs.ErrNoSpace in the chain and leaves the Store writable.
func TestFault_CompactOutputNoSpace(t *testing.T) {
	s, fsys, dir := newCompactStore(t)
	out, err := s.CreateCompactOutput(testOutput())
	require.NoError(t, err)
	used := int64(0)
	for _, n := range listDir(t, fsys, dir) {
		used += diskSize(t, fsys, filepath.Join(dir, n))
	}
	fsys.SetQuota(used + 4) // room for 4 bytes, not a whole record
	_, err = out.Append(testFrame(t, "a", 3))
	require.ErrorIs(t, err, vfs.ErrNoSpace)
	assert.True(t, s.Writable())
	_, err = out.Append(testFrame(t, "a", 3))
	require.Error(t, err, "a failed output takes no more appends")
	require.Error(t, out.Commit(), "a failed output cannot be committed")
	require.NoError(t, out.Abort())
	assert.NotContains(t, listDir(t, fsys, dir), CompactTmpName(testIv(), 3))
}

// TestFault_CompactOutputShortWrite (DD 2.5.7): a Write that returns fewer
// bytes and no error is an error, not a success; the output takes no more
// appends and Abort removes the .tmp.
func TestFault_CompactOutputShortWrite(t *testing.T) {
	s, fsys, dir := newCompactStore(t)
	out, err := s.CreateCompactOutput(testOutput())
	require.NoError(t, err)
	fsys.FailNthPartial(simfs.OpWrite, 1, nil, 4)
	_, err = out.Append(testFrame(t, "a", 3))
	require.ErrorIs(t, err, io.ErrShortWrite)
	assert.True(t, s.Writable())
	require.Error(t, out.Commit(), "a short output cannot be committed")
	require.NoError(t, out.Abort())
	assert.NotContains(t, listDir(t, fsys, dir), CompactTmpName(testIv(), 3))
}

// TestFault_CompactOutputAbortErrors (DD 2.5.7, DD 2.4.2): a failed Close and
// a failed Remove in Abort are both reported, joined; Abort is not retried
// afterwards, and the stray .tmp is left for recovery to delete.
func TestFault_CompactOutputAbortErrors(t *testing.T) {
	s, fsys, dir := newCompactStore(t)
	out, err := s.CreateCompactOutput(testOutput())
	require.NoError(t, err)
	closeErr := errors.New("close failed")
	removeErr := errors.New("remove failed")
	fsys.FailNth(simfs.OpClose, 1, closeErr)
	fsys.FailNth(simfs.OpRemove, 1, removeErr)
	err = out.Abort()
	require.ErrorIs(t, err, closeErr)
	require.ErrorIs(t, err, removeErr)
	require.NoError(t, out.Abort(), "Abort is idempotent even after failing")
	assert.Contains(t, listDir(t, fsys, dir), CompactTmpName(testIv(), 3), "the failed remove leaves the .tmp")
	assert.True(t, s.Writable())
}

// TestStore_CompactOutputRefusedWhenDamaged: a damaged Store takes no
// compaction output (DD 2.7.3).
func TestStore_CompactOutputRefusedWhenDamaged(t *testing.T) {
	s, fsys, _ := newCompactStore(t)
	out, err := s.CreateCompactOutput(testOutput())
	require.NoError(t, err)
	fsys.FailNth(simfs.OpSync, 1, errInjected)
	require.Error(t, s.SyncActive())
	require.False(t, s.Writable())

	_, err = out.Append(testFrame(t, "a", 3))
	require.ErrorIs(t, err, ErrStoreDamaged)
	require.NoError(t, out.Abort())
	_, err = s.CreateCompactOutput(testOutput())
	require.ErrorIs(t, err, ErrStoreDamaged)
}
