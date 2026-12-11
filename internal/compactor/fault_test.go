package compactor

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/index"
	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Failure paths of one merge on a bare Store (DD 2.5.7). The engine's
// TestFault_Compact* run the same points end to end.

// failingSwap is an Index whose UpdateIfBatch always fails.
type failingSwap struct{ *index.KeyDir }

func (failingSwap) UpdateIfBatch([]index.Swap, func(index.Swap)) (int, error) {
	return 0, errInjected
}

// TestFault_CompactorFailures (DD 2.5.7, DD 2.7.3): before the commit a
// failure removes the .tmp and leaves KeyDir and the Store as they were,
// writable unless an fsync failed; after it a failed Register or swap
// damages the Store (the output supersedes the window on disk but is not
// served), and a failed remove of an input does not.
func TestFault_CompactorFailures(t *testing.T) {
	cases := []struct {
		name      string
		arm       func(f *fixture, job *Job)
		committed bool
		damaged   bool
	}{
		{"read input", func(f *fixture, _ *Job) { f.fsys.FailNth(simfs.OpReadAt, 1, errInjected) }, false, false},
		{"write copy", func(f *fixture, _ *Job) { f.fsys.FailNth(simfs.OpWrite, 1, errInjected) }, false, false},
		{"write kept tombstone", func(f *fixture, job *Job) {
			job.CleanPredecessors = false // keeps b's tombstone, the third record copied
			f.fsys.FailNth(simfs.OpWrite, 3, errInjected)
		}, false, false},
		{"sync active segment", func(f *fixture, job *Job) {
			job.SyncActive = true
			f.fsys.FailNth(simfs.OpSync, 1, errInjected)
		}, false, true},
		{"rename", func(f *fixture, _ *Job) { f.fsys.FailNth(simfs.OpRename, 1, errInjected) }, false, false},
		{"register", func(f *fixture, _ *Job) { f.fsys.FailNth(simfs.OpOpen, 1, errInjected) }, true, true},
		{"swap", func(f *fixture, job *Job) { job.Index = failingSwap{f.kd} }, true, true},
		{"remove input", func(f *fixture, _ *Job) { f.fsys.FailNth(simfs.OpRemove, 1, errInjected) }, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, job := hintFixture(t)
			before, _ := f.kd.Get([]byte("a"))
			c.arm(f, &job)

			res, err := Run(context.Background(), job)
			require.ErrorIs(t, err, errInjected)
			assert.Equal(t, c.committed, res.Committed)
			assert.Equal(t, !c.damaged, f.store.Writable())
			if c.damaged {
				require.ErrorIs(t, err, storage.ErrStoreDamaged)
			}
			names, lerr := f.fsys.List(testDir)
			require.NoError(t, lerr)
			for _, n := range names {
				assert.False(t, strings.HasSuffix(n, ".tmp"), "left %s", n)
			}
			if !c.committed {
				got, _ := f.kd.Get([]byte("a"))
				assert.Equal(t, before, got, "KeyDir is untouched before the commit")
			}
			assert.Equal(t, "333", f.value("a"))
		})
	}
}

// TestFault_CompactorStoreDamagedDuringCopy (DD 2.7.3): if the Store starts
// refusing writes while the copy runs (an interval fsync failed), the merge
// does not commit, removes its .tmp and leaves KeyDir alone.
func TestFault_CompactorStoreDamagedDuringCopy(t *testing.T) {
	f, job := hintFixture(t)
	before, _ := f.kd.Get([]byte("a"))
	job.Hooks.AfterCopy = func() { require.Error(t, f.store.Damage(errInjected)) }
	res, err := Run(context.Background(), job)
	require.ErrorIs(t, err, storage.ErrStoreDamaged)
	assert.False(t, res.Committed)
	names, err := f.fsys.List(testDir)
	require.NoError(t, err)
	for _, n := range names {
		assert.False(t, strings.HasSuffix(n, ".tmp"), "left %s", n)
	}
	got, _ := f.kd.Get([]byte("a"))
	assert.Equal(t, before, got)
}

// cancelingIndex cancels the merge's context at the first lookup.
type cancelingIndex struct {
	*index.KeyDir
	cancel context.CancelFunc
}

func (c cancelingIndex) Get(key []byte) (index.Entry, bool) {
	c.cancel()
	return c.KeyDir.Get(key)
}

// TestCompactor_CanceledMidMerge (DD 2.5.7): a ctx canceled during the scan
// or after the copy stops the merge before its commit, with the .tmp
// removed and KeyDir untouched.
func TestCompactor_CanceledMidMerge(t *testing.T) {
	for _, where := range []string{"scan", "after copy"} {
		t.Run(where, func(t *testing.T) {
			f, job := hintFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if where == "scan" {
				job.Index = cancelingIndex{KeyDir: f.kd, cancel: cancel}
			} else {
				job.Hooks.AfterCopy = cancel
			}
			res, err := Run(ctx, job)
			require.ErrorIs(t, err, context.Canceled)
			assert.False(t, res.Committed)
			assert.True(t, f.store.Writable())
			assert.NotContains(t, f.store.SealedIDs(), job.Output)
			assert.Equal(t, "333", f.value("a"))
		})
	}
}

// TestCompactor_KeepsTombstonesWithoutCleanPredecessors (DD 2.5.2): with no
// clean predecessors a tombstone of a key absent from KeyDir is copied,
// counted and described in the hint as a DELETE; with them it is dropped.
func TestCompactor_KeepsTombstonesWithoutCleanPredecessors(t *testing.T) {
	for _, clean := range []bool{true, false} {
		f, job := hintFixture(t)
		job.CleanPredecessors = clean
		res, err := Run(context.Background(), job)
		require.NoError(t, err)
		if clean {
			assert.Zero(t, res.Tombstones)
			continue
		}
		assert.Equal(t, 1, res.Tombstones)
		assert.Equal(t, storage.RecordSize(len("b"), 0), res.TombBytes)
		var tombs []string
		for _, e := range readHint(t, f, job) {
			if e.Type == storage.TypeDelete {
				tombs = append(tombs, string(e.Key))
			}
		}
		assert.Equal(t, []string{"b"}, tombs)
	}
}

// TestCompactor_SyncActiveBeforeCommit (DD 2.5.3): with SyncActive the
// active segment is fsynced before the output is renamed.
func TestCompactor_SyncActiveBeforeCommit(t *testing.T) {
	f, job := hintFixture(t)
	active, _, ok := f.store.Active()
	require.True(t, ok)
	job.SyncActive = true
	mark := len(f.fsys.Log())
	_, err := Run(context.Background(), job)
	require.NoError(t, err)
	log := f.fsys.Log()[mark:]
	syncActive, rename := -1, -1
	for i, entry := range log {
		switch {
		case entry == "sync "+storage.SegmentName(active) && syncActive < 0:
			syncActive = i
		case strings.HasPrefix(entry, "rename ") && rename < 0:
			rename = i
		}
	}
	require.GreaterOrEqual(t, syncActive, 0, "the active segment was synced: %v", log)
	assert.Less(t, syncActive, rename, "before the commit's rename")
}
