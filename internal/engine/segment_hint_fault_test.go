package engine

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Faults on the recovery side of segment hint files and on their removal
// (DD 2.2.3, DD 2.4.2, DD 2.4.5, DD 2.4.6, DD 2.7.2; ARCHITECTURE §5.4, §8).

// TestFault_SegmentHintRecoverySizeData (DD 2.4.6, ARCHITECTURE §8): a
// failed Open, Size or Close of a hinted segment while it is sized for its
// hint fails Open with ErrIO, leaves the directory unchanged, and the next
// Open still trusts every hint.
func TestFault_SegmentHintRecoverySizeData(t *testing.T) {
	cases := []struct {
		name string
		op   simfs.Op
	}{
		{"open data", simfs.OpOpen},
		{"size data", simfs.OpSize},
		{"close data", simfs.OpClose},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sim := simfs.New()
			opts := testOptions(limits{})
			h, hinted := hintedDir(t, sim, opts)
			before := snapshot(t, sim, testDir)

			// The first file in replay order is a hinted segment, and its
			// sizing is the first Open, Size and Close of recovery.
			sim.FailNth(c.op, 1, nil)
			e, err := Open(sim, testDir, opts)
			require.Error(t, err)
			assert.Nil(t, e)
			assert.False(t, sim.Disarm(c.op), "the fault fired")
			requireTranslatedIO(t, err, simfs.ErrInjected)
			requireOnlyEngineError(t, err, ErrIO)
			assert.Equal(t, before, snapshot(t, sim, testDir), "the directory is unchanged")
			requireLockFree(t, sim, testDir)

			e, atOpen, _ := reopenCounting(t, sim, opts)
			for _, id := range hinted {
				assert.Zero(t, atOpen[storage.SegmentName(id)], "seg %d: the hint is still trusted", id)
			}
			h.check(t, e)
		})
	}
}

// TestFault_SegmentHintRecoveryRead (DD 2.4.6, DD 3.5): a failed read of a
// segment hint's header, or a short read that returns no error, rejects
// that hint only. A warning is logged, that segment is scanned instead and
// its hint deleted, the other segments still load from their hints, the
// KeyDir equals a full scan, and Open succeeds.
func TestFault_SegmentHintRecoveryRead(t *testing.T) {
	cases := []struct {
		name  string
		short bool // a short count with no error, else a failed read
	}{
		{"read fails", false},
		{"read short without error", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sim := simfs.New()
			opts := testOptions(limits{})
			h, hinted := hintedDir(t, sim, opts)
			want, wantLive := fullScanKeyDir(t, sim, opts, h)
			logs := newLogRecorder()
			opts.Logger = logs.logger()

			// Recovery's first read is the header of the first hint in
			// replay order, that of hinted[0].
			counting := newReadCountFS(sim)
			if c.short {
				sim.FailNthPartial(simfs.OpReadAt, 1, nil, 5)
			} else {
				sim.FailNth(simfs.OpReadAt, 1, nil)
			}
			e, err := Open(counting, testDir, opts)
			require.NoError(t, err, "a bad hint never fails Open")
			t.Cleanup(func() { require.NoError(t, e.Close()) })
			assert.False(t, sim.Disarm(simfs.OpReadAt), "the fault fired")
			atOpen := counting.counts()
			checkInvariants(t, sim, testDir, e)
			checkCounters(t, sim, testDir, e)

			assert.True(t, logs.has(warnHintRejected), "a warning is logged")
			assert.Positive(t, atOpen[storage.SegmentName(hinted[0])], "the segment of the rejected hint is scanned")
			for _, id := range hinted[1:] {
				assert.Zero(t, atOpen[storage.SegmentName(id)], "seg %d: its hint is still trusted", id)
			}
			assert.NotContains(t, mustList(t, sim, testDir), segmentHintNames(hinted[0])[0], "the rejected hint is deleted")
			assert.Equal(t, want, keydirOf(e, h))
			assert.Equal(t, wantLive, e.liveBytes.Load())
			h.check(t, e)
		})
	}
}

// TestFault_SegmentHintRecoveryRemoveRejected (DD 2.4.5, DD 2.4.6, DD 2.7.2,
// DD 2.4.4): a failed Remove or SyncDir while recovery deletes a segment
// hint, one that failed a trust rule or one whose segment's torn tail is
// about to be cut, fails Open. The tail is not cut before the hint is gone,
// and the next Open finishes the job with the full state.
func TestFault_SegmentHintRecoveryRemoveRejected(t *testing.T) {
	type scenario struct {
		name  string
		setup func(t *testing.T, sim *simfs.SimFS, opts Options) (check func(testing.TB, *Engine), hint, data string)
	}
	scenarios := []scenario{
		{"rejected hint", func(t *testing.T, sim *simfs.SimFS, opts Options) (func(testing.TB, *Engine), string, string) {
			h, hinted := hintedDir(t, sim, opts)
			hint := storage.SegmentHintName(hinted[0])
			flipByte(t, sim, testDir, hint, storage.HintHeaderSize+3)
			return h.check, hint, storage.SegmentName(hinted[0])
		}},
		{"cut tail of the last segment", func(t *testing.T, sim *simfs.SimFS, _ Options) (func(testing.TB, *Engine), string, string) {
			hintedLastSegment(t, sim)
			appendBytes(t, sim, testDir, seg(1).String(), damageByRule(t, "short payload").bytes)
			return func(t testing.TB, e *Engine) {
				assertValue(t, e, "a", "1")
				assertValue(t, e, "b", "2")
			}, storage.SegmentHintName(1), seg(1).String()
		}},
	}
	for _, sc := range scenarios {
		for _, op := range []simfs.Op{simfs.OpRemove, simfs.OpSyncDir} {
			t.Run(sc.name+"/"+string(op), func(t *testing.T) {
				sim := simfs.New()
				opts := testOptions(limits{})
				check, hint, data := sc.setup(t, sim, opts)
				before := snapshot(t, sim, testDir)

				nth := 1
				if op == simfs.OpSyncDir {
					nth += openParentSyncs // after the parent syncs of createDir
				}
				sim.FailNth(op, nth, nil)
				e, err := Open(sim, testDir, opts)
				require.Error(t, err)
				assert.Nil(t, e)
				assert.False(t, sim.Disarm(op), "the fault fired")
				requireTranslatedIO(t, err, simfs.ErrInjected)
				after := snapshot(t, sim, testDir)
				if op == simfs.OpRemove {
					assert.Equal(t, before, after, "nothing changed")
				} else {
					assert.NotContains(t, after, hint, "the removal was done, not yet synced")
				}
				assert.Equal(t, before[data], after[data], "the segment is not cut before its hint is gone")
				requireLockFree(t, sim, testDir)

				e = reopen(t, sim, sim, testDir, opts)
				check(t, e)
				assert.Contains(t, segmentHintFiles(t, sim, testDir), hint, "a fresh hint is written for the segment")
			})
		}
	}
}

// TestFault_SegmentHintDropRemove (DD 2.2.3.5, DD 2.4.2, DD 2.5.6): two
// faults at once, a merge whose input segment's hint cannot be removed by
// Drop (the fault) and then a restart. The merge is committed, so the data
// still equals the model, and the next Open deletes the stray hint, which
// has no data file, and queues nothing for the merged segments.
func TestFault_SegmentHintDropRemove(t *testing.T) {
	for _, mode := range restartModes() {
		t.Run(mode.name, func(t *testing.T) {
			sim := simfs.New()
			opts := testOptions(limits{})
			h, hinted := hintedDir(t, sim, opts)
			e := reopen(t, sim, sim, testDir, opts)
			require.NotEmpty(t, hinted)

			// Removes during a merge are Drop's alone: hint of the first
			// input is the first.
			sim.FailNth(simfs.OpRemove, 1, nil)
			err := e.Compact(context.Background())
			require.Error(t, err)
			requireTranslatedIO(t, err, simfs.ErrInjected)
			assert.False(t, sim.Disarm(simfs.OpRemove), "the fault fired")
			assert.Contains(t, segmentHintFiles(t, sim, testDir), storage.SegmentHintName(hinted[0]),
				"the stray hint stays")
			h.check(t, e)
			require.NoError(t, e.Close())

			mode.restart(t, sim, opts, h)
			e = reopen(t, sim, sim, testDir, opts)
			h.check(t, e)
			for _, name := range segmentHintFiles(t, sim, testDir) {
				assert.NotEqual(t, storage.SegmentHintName(hinted[0]), name, "recovery deleted the stray hint")
			}
			_, err = sim.Open(filepath.Join(testDir, storage.SegmentName(hinted[0])))
			assert.Error(t, err, "the merged input is gone")
		})
	}
}
