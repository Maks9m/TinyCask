package compactor

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/index"
	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Hint writing by the merge (DD 2.5.4, ARCHITECTURE §5.5 step 4). Names
// contain "Hint" for the G6 verification command.

var errInjected = errors.New("injected fault")

// hintFixture fills a fixture with garbage across two sealed segments and
// returns the job: keys a and c are live, b is deleted, a was rewritten.
func hintFixture(t *testing.T) (*fixture, Job) {
	t.Helper()
	f := newFixture(t)
	f.put("a", "1")
	f.put("b", "22")
	require.NoError(t, f.store.Roll(2))
	f.put("a", "333")
	f.put("c", "")
	f.del("b")
	return f, f.job()
}

// readHint returns the entries of the hint of job's output, checked
// against the data file.
func readHint(t *testing.T, f *fixture, job Job) []storage.HintEntry {
	t.Helper()
	name := job.OutputName()
	data, err := f.fsys.Open(filepath.Join(testDir, name.String()))
	require.NoError(t, err)
	size, err := data.Size()
	require.NoError(t, err)
	require.NoError(t, data.Close())

	h, err := f.fsys.Open(filepath.Join(testDir, name.WithKind(storage.KindHint).String()))
	require.NoError(t, err)
	defer func() { require.NoError(t, h.Close()) }()
	var out []storage.HintEntry
	require.NoError(t, storage.ReadHint(h, name, size, func(e storage.HintEntry) error {
		e.Key = bytes.Clone(e.Key)
		out = append(out, e)
		return nil
	}))
	return out
}

// TestCompactorHint_DescribesEveryCopy (DD 2.2.2, DD 2.5.4): the hint has
// one entry per copied record, in file order, and each entry is exactly
// what the swap put in KeyDir, so loading the hint rebuilds that KeyDir.
func TestCompactorHint_DescribesEveryCopy(t *testing.T) {
	f, job := hintFixture(t)
	res, err := Run(context.Background(), job)
	require.NoError(t, err)
	require.NoError(t, res.HintErr)

	entries := readHint(t, f, job)
	require.Len(t, entries, res.Copied)
	require.Equal(t, 2, res.Copied)
	for _, he := range entries {
		assert.Equal(t, storage.TypePut, he.Type, "%s", he.Key)
		got, ok := f.kd.Get(he.Key)
		require.True(t, ok, "%s", he.Key)
		assert.Equal(t, index.Entry{
			FileID: job.Output, ValueSize: he.ValueSize, ValueOffset: he.ValueOffset, Timestamp: he.Timestamp,
		}, got, "%s", he.Key)
	}
	assert.Equal(t, "333", f.value("a"))
	assert.Empty(t, f.value("c"))
}

// TestCompactorHint_FailureKeepsTheMerge (DD 2.5.4): a hint that cannot be
// written, without a failed fsync, leaves the merge complete: KeyDir is
// swapped, the inputs are gone, and Result.HintErr says why there is no
// hint.
func TestCompactorHint_FailureKeepsTheMerge(t *testing.T) {
	f, job := hintFixture(t)
	f.fsys.FailNth(simfs.OpCreate, 2, errInjected) // 1 is the .tmp
	res, err := Run(context.Background(), job)
	require.NoError(t, err)
	require.ErrorIs(t, res.HintErr, errInjected)
	assert.True(t, f.store.Writable())
	assert.Equal(t, 2, res.Swapped)
	assert.Equal(t, []uint32{job.Output}, f.store.SealedIDs(), "inputs dropped")
	names, err := f.fsys.List(testDir)
	require.NoError(t, err)
	assert.NotContains(t, names, storage.HintName(job.Interval, job.Output))
	assert.NotContains(t, names, storage.HintTmpName(job.Interval, job.Output))
	assert.Equal(t, "333", f.value("a"))
}

// TestCompactorHint_SyncFailureFailsTheMerge (DD 2.5.7, DD 2.7.3): a failed
// fsync of the hint damages the Store and stops the merge after its commit:
// KeyDir still points at the inputs, which are still readable.
func TestCompactorHint_SyncFailureFailsTheMerge(t *testing.T) {
	f, job := hintFixture(t)
	f.fsys.FailNth(simfs.OpSync, 2, errInjected) // 1 is the output's
	res, err := Run(context.Background(), job)
	require.ErrorIs(t, err, errInjected)
	require.ErrorIs(t, err, storage.ErrStoreDamaged)
	assert.True(t, res.Committed)
	assert.Zero(t, res.Swapped)
	assert.False(t, f.store.Writable())
	e, ok := f.kd.Get([]byte("a"))
	require.True(t, ok)
	assert.Less(t, e.FileID, job.Output, "KeyDir was not swapped")
	assert.Equal(t, "333", f.value("a"))
}
