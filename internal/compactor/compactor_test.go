package compactor

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/index"
	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Unit tests of the merge on a bare Store and KeyDir; the engine's tests
// cover Compact end to end. Names contain "Compact" for the G5
// verification command.

const testDir = "/data"

// fixture is a Store plus KeyDir that tests fill the way the engine would:
// append, then point KeyDir at the record.
type fixture struct {
	t     *testing.T
	store *storage.Store
	kd    *index.KeyDir
	fsys  *simfs.SimFS
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	fsys := simfs.New()
	require.NoError(t, fsys.MkdirAll(testDir))
	s := storage.NewStore(fsys, testDir)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	require.NoError(t, s.CreateActive(1))
	return &fixture{t: t, store: s, kd: index.New(), fsys: fsys}
}

// put appends a PUT and points KeyDir at it, as the commit path does.
func (f *fixture) put(key, value string) index.Entry {
	f.t.Helper()
	frame, err := storage.Encode(storage.Record{Timestamp: 7, Type: storage.TypePut, Key: []byte(key), Value: []byte(value)})
	require.NoError(f.t, err)
	id, off, err := f.store.Append(frame)
	require.NoError(f.t, err)
	e := index.Entry{FileID: id, ValueSize: uint32(len(value)), ValueOffset: storage.ValueOffset(off, len(key)), Timestamp: 7}
	f.kd.Put([]byte(key), e)
	return e
}

// del appends a tombstone and removes the key from KeyDir.
func (f *fixture) del(key string) {
	f.t.Helper()
	frame, err := storage.Encode(storage.Record{Timestamp: 7, Type: storage.TypeDelete, Key: []byte(key)})
	require.NoError(f.t, err)
	_, _, err = f.store.Append(frame)
	require.NoError(f.t, err)
	f.kd.Delete([]byte(key))
}

// job is a full merge: it rolls the active segment A to A+2, reserving
// A+1, and takes every sealed file, which has clean predecessors.
func (f *fixture) job() Job {
	f.t.Helper()
	active, _, ok := f.store.Active()
	require.True(f.t, ok)
	require.NoError(f.t, f.store.Roll(active+2))
	inputs := f.store.SealedFiles()
	require.NotEmpty(f.t, inputs)
	return Job{
		Store:             f.store,
		Index:             f.kd,
		Output:            active + 1,
		Interval:          inputs[0].Interval().Union(inputs[len(inputs)-1].Interval()),
		Inputs:            f.store.SealedIDs(),
		CleanPredecessors: true,
	}
}

// value reads key's current value through KeyDir and the Store.
func (f *fixture) value(key string) string {
	f.t.Helper()
	e, ok := f.kd.Get([]byte(key))
	require.True(f.t, ok, key)
	buf, err := f.store.ReadAt(e.FileID, storage.RecordOffset(e.ValueOffset, len(key)), storage.RecordSize(len(key), e.ValueSize))
	require.NoError(f.t, err)
	rec, err := storage.Decode(buf)
	require.NoError(f.t, err)
	require.Equal(f.t, key, string(rec.Key))
	return string(rec.Value)
}

// TestCompactor_CopiesOnlyExactlyLiveRecords (DD 2.5.2): a record is copied
// only if KeyDir points at its exact (FileID, ValueOffset). Older versions,
// tombstones and deleted keys are dropped.
func TestCompactor_CopiesOnlyExactlyLiveRecords(t *testing.T) {
	f := newFixture(t)
	f.put("a", "old")
	f.put("b", "keep")
	f.put("a", "new") // same file: only the second "a" is live
	f.put("gone", "x")
	require.NoError(t, f.store.Roll(2))
	f.del("gone")
	f.put("c", "v")
	job := f.job()

	res, err := Run(context.Background(), job)
	require.NoError(t, err)
	assert.True(t, res.Committed)
	assert.Equal(t, 3, res.Copied)
	assert.Equal(t, 3, res.Swapped)
	for key, want := range map[string]string{"a": "new", "b": "keep", "c": "v"} {
		assert.Equal(t, want, f.value(key))
		e, _ := f.kd.Get([]byte(key))
		assert.Equal(t, job.Output, e.FileID, key)
	}
	_, ok := f.kd.Get([]byte("gone"))
	assert.False(t, ok)
	assert.Equal(t, []uint32{job.Output}, f.store.SealedIDs(), "inputs dropped")
	assert.Equal(t, res.OutputBytes, int64(3*storage.HeaderSize+len("anew")+len("bkeep")+len("cv")))
}

// TestCompactor_SameOffsetOtherFileIsNotLive (DD 2.5.2): a matching offset
// in another file is not enough; the FileID must match too.
func TestCompactor_SameOffsetOtherFileIsNotLive(t *testing.T) {
	f := newFixture(t)
	f.put("k", "v1")
	require.NoError(t, f.store.Roll(2))
	first, _ := f.kd.Get([]byte("k"))
	second := f.put("k", "v2")
	require.Equal(t, first.ValueOffset, second.ValueOffset, "same offset, other file")
	job := f.job()

	res, err := Run(context.Background(), job)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Copied, "only the file-2 record")
	assert.Equal(t, "v2", f.value("k"))
}

// TestCompactor_IncrementalPutDuringStepBelowOutputWins (DD 2.5.5): a step
// does not roll, so the active segment's ID can be below the output's M. A
// Put made during the step lands there, and the exact-match swap must not
// overwrite it with the copy; the condition "FileID < M" would. The keys
// that did move report their record sizes per input file.
func TestCompactor_IncrementalPutDuringStepBelowOutputWins(t *testing.T) {
	f := newFixture(t)
	f.put("k", "v1")
	other := f.put("other", "x")
	require.NoError(t, f.store.Roll(2)) // seg 1 sealed, seg 2 active
	const m = 9                         // reserved above the active segment
	job := Job{
		Store:    f.store,
		Index:    f.kd,
		Output:   m,
		Interval: storage.Interval{Lo: 1, Hi: 1},
		Inputs:   []uint32{1},
	}
	var during index.Entry
	job.AfterCopy = func() { during = f.put("k", "v2") }

	res, err := Run(context.Background(), job)
	require.NoError(t, err)
	require.Equal(t, uint32(2), during.FileID, "the Put landed in the active segment, below M")
	assert.Equal(t, 2, res.Copied)
	assert.Equal(t, 1, res.Swapped, "only \"other\" moves")
	got, _ := f.kd.Get([]byte("k"))
	assert.Equal(t, during, got, "the Put during the step wins over the copy")
	assert.Equal(t, "v2", f.value("k"))
	moved, _ := f.kd.Get([]byte("other"))
	assert.Equal(t, uint32(m), moved.FileID)
	assert.Equal(t, map[uint32]int64{1: storage.RecordSize(len("other"), other.ValueSize)}, res.SwappedFrom)
	assert.Equal(t, []uint32{m}, f.store.SealedIDs(), "the output replaced its window, above the active segment")
}

// batchWatcher records the size of every UpdateIfBatch call.
type batchWatcher struct {
	*index.KeyDir
	sizes []int
}

func (w *batchWatcher) UpdateIfBatch(items []index.Swap, onSwap func(index.Swap)) (int, error) {
	w.sizes = append(w.sizes, len(items))
	return w.KeyDir.UpdateIfBatch(items, onSwap)
}

// TestCompactor_SwapsInBatchesOfAtMost1024 (DD 2.5.5): the swap takes the
// KeyDir lock once per batch of at most index.MaxBatch keys.
func TestCompactor_SwapsInBatchesOfAtMost1024(t *testing.T) {
	const keys = 2*index.MaxBatch + 5
	f := newFixture(t)
	for i := range keys {
		f.put(fmt.Sprintf("k%05d", i), "v")
	}
	job := f.job()
	w := &batchWatcher{KeyDir: f.kd}
	job.Index = w

	res, err := Run(context.Background(), job)
	require.NoError(t, err)
	assert.Equal(t, keys, res.Swapped)
	assert.Equal(t, []int{index.MaxBatch, index.MaxBatch, 5}, w.sizes)
}

// TestCompactor_SwapsExactlyOneFullBatch (DD 2.5.5): exactly index.MaxBatch
// keys take one batch, with no empty batch after it.
func TestCompactor_SwapsExactlyOneFullBatch(t *testing.T) {
	f := newFixture(t)
	for i := range index.MaxBatch {
		f.put(fmt.Sprintf("k%05d", i), "v")
	}
	job := f.job()
	w := &batchWatcher{KeyDir: f.kd}
	job.Index = w
	_, err := Run(context.Background(), job)
	require.NoError(t, err)
	assert.Equal(t, []int{index.MaxBatch}, w.sizes)
}

// TestCompactor_RejectsBadJobs (DD 2.5.1): the window must be non-empty,
// name each file once and lie below the output; a bad job touches nothing.
func TestCompactor_RejectsBadJobs(t *testing.T) {
	f := newFixture(t)
	f.put("k", "v")
	job := f.job()
	before := f.fsys.Log()
	for name, bad := range map[string]Job{
		"input at output": {Store: f.store, Index: f.kd, Output: 2, Inputs: []uint32{1, 2}},
		"input twice":     {Store: f.store, Index: f.kd, Output: 2, Inputs: []uint32{1, 1}},
		"empty window":    {Store: f.store, Index: f.kd, Output: 2},
		"no store":        {Index: f.kd, Output: 2, Inputs: []uint32{1}},
		"no index":        {Store: f.store, Output: 2, Inputs: []uint32{1}},
		"interval at output": {
			Store: f.store, Index: f.kd, Output: 2, Interval: storage.Interval{Lo: 1, Hi: 2}, Inputs: []uint32{1},
		},
	} {
		_, err := Run(context.Background(), bad)
		require.Error(t, err, name)
	}
	assert.Equal(t, before, f.fsys.Log(), "no file was touched")
	_, err := Run(context.Background(), job)
	require.NoError(t, err)
}

// TestCompactor_HooksRunAtTheirSteps (ARCHITECTURE §6): AfterCopy runs
// before the commit, AfterSwap after the swap and before the drop.
func TestCompactor_HooksRunAtTheirSteps(t *testing.T) {
	f := newFixture(t)
	f.put("k", "v")
	job := f.job()
	var order []string
	job.AfterCopy = func() {
		order = append(order, "copy")
		e, _ := f.kd.Get([]byte("k"))
		assert.Equal(t, uint32(1), e.FileID, "not swapped yet")
	}
	job.AfterSwap = func() {
		order = append(order, "swap")
		e, _ := f.kd.Get([]byte("k"))
		assert.Equal(t, job.Output, e.FileID, "swapped")
		assert.Contains(t, f.store.SealedIDs(), uint32(1), "inputs not dropped yet")
	}
	_, err := Run(context.Background(), job)
	require.NoError(t, err)
	assert.Equal(t, []string{"copy", "swap"}, order)
}

// TestCompactor_CanceledBeforeCopyChangesNothing (DD 2.5.7): a ctx that is
// already done stops the merge before any file is created.
func TestCompactor_CanceledBeforeCopyChangesNothing(t *testing.T) {
	f := newFixture(t)
	f.put("k", "v")
	job := f.job()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	before := f.fsys.Log()
	res, err := Run(ctx, job)
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, res.Committed)
	assert.Equal(t, before, f.fsys.Log())
	assert.Equal(t, "v", f.value("k"))
}
