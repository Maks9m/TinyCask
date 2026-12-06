package engine

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Faults on the recovery side of hint files (DD 2.4.6, DD 2.5 "a hint never
// outweighs its data file"; ARCHITECTURE §5.4 steps 3 and 5, §8).

// TestFault_HintRecoveryRead: a failed Open, a failed or short ReadAt, or a
// failed Close of the hint handle rejects the hint: a warning is logged, the
// data file is scanned, the hint is removed at step 5, the KeyDir equals the
// full scan, and Open succeeds.
func TestFault_HintRecoveryRead(t *testing.T) {
	cases := []struct {
		name    string
		op      simfs.Op
		n       int
		partial int
		short   bool // a short count with no error
	}{
		// Open #1 sizes compact_M.data, Open #2 is the hint.
		{"open hint", simfs.OpOpen, 2, 0, false},
		// Size #1 sizes compact_M.data, Size #2 the hint.
		{"size hint", simfs.OpSize, 2, 0, false},
		{"readat fails", simfs.OpReadAt, 1, 0, false},
		{"readat fails with a prefix", simfs.OpReadAt, 1, 5, false},
		{"readat short without error", simfs.OpReadAt, 1, 5, true},
		{"readat later entry fails", simfs.OpReadAt, 2, 0, false},
		// Close #1 closes the sizing handle, Close #2 the hint.
		{"close hint", simfs.OpClose, 2, 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sim := simfs.New()
			opts := testOptions(limits{})
			h := buildHinted(t, sim, opts)
			want, wantLive := fullScanKeyDir(t, sim, opts, h)

			logs := newLogRecorder()
			opts.Logger = logs.logger()
			switch {
			case c.short:
				sim.FailNthPartial(c.op, c.n, nil, c.partial)
			case c.partial > 0:
				sim.FailNthPartial(c.op, c.n, simfs.ErrInjected, c.partial)
			default:
				sim.FailNth(c.op, c.n, nil)
			}
			e, err := Open(sim, testDir, opts)
			require.NoError(t, err, "a bad hint never fails Open")
			t.Cleanup(func() { require.NoError(t, e.Close()) })
			assert.False(t, sim.Disarm(c.op), "the fault fired")

			assert.True(t, logs.has(warnHintRejected), "a warning is logged")
			assert.NotContains(t, mustList(t, sim, testDir), mergedHintName(mergeOutputID), "the hint is deleted at step 5")
			assert.Equal(t, want, keydirOf(e, h))
			assert.Equal(t, wantLive, e.liveBytes.Load())
			checkInvariants(t, sim, testDir, e)
			h.check(t, e)
		})
	}
}

// TestFault_HintRecoverySizeData (DD 2.4.6, ARCHITECTURE §8): a failed Open,
// Size or Close of the compaction output while sizing it for the hint fails
// Open with ErrCorrupt, leaves the directory unchanged, and the next Open
// succeeds with the full state.
func TestFault_HintRecoverySizeData(t *testing.T) {
	cases := []struct {
		name string
		op   simfs.Op
		n    int
	}{
		{"open data", simfs.OpOpen, 1},
		{"size data", simfs.OpSize, 1},
		{"close data", simfs.OpClose, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sim := simfs.New()
			opts := testOptions(limits{})
			h := buildHinted(t, sim, opts)
			before := snapshot(t, sim, testDir)

			sim.FailNth(c.op, c.n, nil)
			e, err := Open(sim, testDir, opts)
			require.Error(t, err)
			assert.Nil(t, e)
			assert.False(t, sim.Disarm(c.op), "the fault fired")
			requireTranslatedIO(t, err, simfs.ErrInjected)
			requireOnlyEngineError(t, err, ErrCorrupt)
			assert.Equal(t, before, snapshot(t, sim, testDir), "the directory is unchanged")
			requireLockFree(t, sim, testDir)

			e, atOpen, _ := reopenCounting(t, sim, opts)
			assert.Zero(t, atOpen[mergedName(mergeOutputID)], "the hint is still trusted")
			h.check(t, e)
		})
	}
}

// TestFault_HintRecoveryRemoveRejected (DD 2.4.5, DD 2.4.6, DD 2.7.2): a
// failed Remove or SyncDir of a rejected hint at step 5 fails Open; the next
// Open finishes the job.
func TestFault_HintRecoveryRemoveRejected(t *testing.T) {
	for _, op := range []simfs.Op{simfs.OpRemove, simfs.OpSyncDir} {
		t.Run(string(op), func(t *testing.T) {
			sim := simfs.New()
			opts := testOptions(limits{})
			h := buildHinted(t, sim, opts)
			path := filepath.Join(testDir, mergedHintName(mergeOutputID))
			bad := readFile(t, sim, path)
			bad[0] ^= 0x01 // header magic
			rewriteFile(t, sim, path, bad)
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
				assert.NotContains(t, after, mergedHintName(mergeOutputID))
			}
			requireLockFree(t, sim, testDir)

			e = reopen(t, sim, sim, testDir, opts)
			assert.NotContains(t, mustList(t, sim, testDir), mergedHintName(mergeOutputID))
			h.check(t, e)
		})
	}
}
