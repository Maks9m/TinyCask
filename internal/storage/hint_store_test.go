package storage

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Writing, reading and dropping hint files through the Store (DD 2.5.4,
// DD 2.5.6, ARCHITECTURE §5.5 steps 4 and 7).

// committedOutput commits compact_3.data holding one record ("a", 3-byte
// value) on a newCompactStore and returns it with its hint entries.
func committedOutput(tb testing.TB) (*Store, *simfs.SimFS, string, *CompactOutput, *HintWriter) {
	tb.Helper()
	s, fsys, dir := newCompactStore(tb)
	out, err := s.CreateCompactOutput(testOutput())
	require.NoError(tb, err)
	off, err := out.Append(testFrame(tb, "a", 3))
	require.NoError(tb, err)
	require.NoError(tb, out.Commit())
	w := &HintWriter{}
	require.NoError(tb, w.Add(HintEntry{Key: []byte("a"), Timestamp: 1, Type: TypePut, ValueSize: 3, ValueOffset: ValueOffset(off, 1)}))
	return s, fsys, dir, out, w
}

// readHintFile runs ReadHint on dir's hint for data file data of dataSize.
func readHintFile(tb testing.TB, fsys *simfs.SimFS, dir string, data FileName, dataSize int64) ([]HintEntry, error) {
	tb.Helper()
	f, err := fsys.Open(filepath.Join(dir, data.WithKind(KindHint).String()))
	require.NoError(tb, err)
	defer func() { require.NoError(tb, f.Close()) }()
	var got []HintEntry
	err = ReadHint(f, data, dataSize, func(e HintEntry) error {
		e.Key = slices.Clone(e.Key)
		got = append(got, e)
		return nil
	})
	return got, err
}

// TestStore_HintWriteOrder (DD 2.5.4, DD 2.7.2): the hint is written to
// .hint.tmp, synced before its rename, and the directory is synced after
// it; ReadHint then trusts the file against the data file.
func TestStore_HintWriteOrder(t *testing.T) {
	s, fsys, dir, out, w := committedOutput(t)
	mark := len(fsys.Log())
	require.NoError(t, out.WriteHint(w))
	tmp, final := HintTmpName(testIv(), 3), HintName(testIv(), 3)
	assert.Equal(t, []string{
		"create " + tmp,
		"write " + tmp,
		"sync " + tmp,
		"close " + tmp,
		"rename " + tmp + " " + final,
		"syncdir " + filepath.Base(dir),
	}, opsSince(fsys, mark))
	assert.True(t, s.Writable())

	got, err := readHintFile(t, fsys, dir, out.Name(), out.Size())
	require.NoError(t, err)
	assert.Equal(t, []HintEntry{{Key: []byte("a"), Timestamp: 1, Type: TypePut, ValueSize: 3, ValueOffset: HeaderSize + 1}}, got)
}

// TestStore_HintRefusedBeforeCommit: a hint never exists for an output
// that is not yet compact_<Lo>_<Hi>_<M>.data.
func TestStore_HintRefusedBeforeCommit(t *testing.T) {
	s, fsys, dir := newCompactStore(t)
	out, err := s.CreateCompactOutput(testOutput())
	require.NoError(t, err)
	require.Error(t, out.WriteHint(&HintWriter{}))
	assert.NotContains(t, listDir(t, fsys, dir), HintTmpName(testIv(), 3))
	require.NoError(t, out.Abort())
}

// TestFault_HintWrite (DD 2.5.4, DD 2.5.7, DD 2.7.3): a failed fsync of the
// hint or of the directory damages the Store; any other failure removes the
// .hint.tmp and leaves the Store writable with no hint. The data file is
// untouched either way.
func TestFault_HintWrite(t *testing.T) {
	cases := []struct {
		name        string
		op          simfs.Op
		partial     int // >0: the write applies this many bytes first
		wantDamaged bool
		wantHint    bool // compact_3.hint remains
	}{
		{"failed create", simfs.OpCreate, 0, false, false},
		{"failed write", simfs.OpWrite, 0, false, false},
		{"short write", simfs.OpWrite, 30, false, false},
		{"failed sync", simfs.OpSync, 0, true, false},
		{"failed close", simfs.OpClose, 0, false, false},
		{"failed rename", simfs.OpRename, 0, false, false},
		{"failed dir sync", simfs.OpSyncDir, 0, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, fsys, dir, out, w := committedOutput(t)
			dataBefore := diskSize(t, fsys, filepath.Join(dir, CompactName(testIv(), 3)))
			if c.partial > 0 {
				fsys.FailNthPartial(c.op, 1, errInjected, c.partial)
			} else {
				fsys.FailNth(c.op, 1, errInjected)
			}
			err := out.WriteHint(w)
			require.ErrorIs(t, err, errInjected)
			assert.False(t, fsys.Disarm(c.op), "the fault fired")
			assert.Equal(t, c.wantDamaged, !s.Writable(), "store damaged")
			if c.wantDamaged {
				require.ErrorIs(t, err, ErrStoreDamaged)
			}

			names := listDir(t, fsys, dir)
			assert.NotContains(t, names, HintTmpName(testIv(), 3), "no .hint.tmp is left behind")
			assert.Equal(t, c.wantHint, slices.Contains(names, HintName(testIv(), 3)), "hint present")
			assert.Equal(t, dataBefore, diskSize(t, fsys, filepath.Join(dir, CompactName(testIv(), 3))), "data file untouched")
		})
	}
}

// TestFault_HintWriteCleanupFails: when removing the .hint.tmp fails too,
// both errors are returned and the Store stays writable; recovery deletes
// the stray .hint.tmp (DD 2.4.2).
func TestFault_HintWriteCleanupFails(t *testing.T) {
	s, fsys, dir, out, w := committedOutput(t)
	fsys.FailNth(simfs.OpWrite, 1, errInjected)
	fsys.FailNth(simfs.OpRemove, 1, errHintRead)
	err := out.WriteHint(w)
	require.ErrorIs(t, err, errInjected)
	require.ErrorIs(t, err, errHintRead)
	assert.True(t, s.Writable())
	assert.Contains(t, listDir(t, fsys, dir), HintTmpName(testIv(), 3))
}

// TestStore_HintRefusedWhenDamaged: a damaged Store writes no hint.
func TestStore_HintRefusedWhenDamaged(t *testing.T) {
	s, fsys, dir, out, w := committedOutput(t)
	fsys.FailNth(simfs.OpSync, 1, errInjected)
	require.Error(t, s.SyncActive())
	require.ErrorIs(t, out.WriteHint(w), ErrStoreDamaged)
	assert.NotContains(t, listDir(t, fsys, dir), HintTmpName(testIv(), 3))
}

// TestStore_HintDroppedWithItsDataFile (DD 2.5.6): dropping a compaction
// output deletes its hint before the directory sync; one without a hint
// drops cleanly.
func TestStore_HintDroppedWithItsDataFile(t *testing.T) {
	s, fsys, dir, out, w := committedOutput(t)
	require.NoError(t, out.WriteHint(w))
	require.NoError(t, s.Register(out.Name()))
	mark := len(fsys.Log())
	require.NoError(t, s.Drop([]uint32{3}))
	ops := opsSince(fsys, mark)
	assert.Contains(t, ops, "remove "+HintName(testIv(), 3))
	assert.Equal(t, "syncdir "+filepath.Base(dir), ops[len(ops)-1])
	names := listDir(t, fsys, dir)
	assert.NotContains(t, names, HintName(testIv(), 3))
	assert.NotContains(t, names, CompactName(testIv(), 3))

	// compact_ file with no hint: the missing hint is not an error.
	out2, err := s.CreateCompactOutput(testOutput())
	require.NoError(t, err)
	_, err = out2.Append(testFrame(t, "b", 1))
	require.NoError(t, err)
	require.NoError(t, out2.Commit())
	require.NoError(t, s.Register(out2.Name()))
	require.NoError(t, s.Drop([]uint32{3}))
}

// TestFault_HintRemoveInDrop: a failed hint remove is reported, the data
// file is still removed and the directory still synced.
func TestFault_HintRemoveInDrop(t *testing.T) {
	s, fsys, dir, out, w := committedOutput(t)
	require.NoError(t, out.WriteHint(w))
	require.NoError(t, s.Register(out.Name()))
	fsys.FailNth(simfs.OpRemove, 1, errInjected)
	require.ErrorIs(t, s.Drop([]uint32{3}), errInjected)
	assert.True(t, s.Writable())
	names := listDir(t, fsys, dir)
	assert.Contains(t, names, HintName(testIv(), 3), "recovery removes the orphan hint")
	assert.NotContains(t, names, CompactName(testIv(), 3))
}
