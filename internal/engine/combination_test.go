package engine

import (
	"context"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Two conditions at once (DD 3.1, "комбінації збоїв"): each test pairs two
// situations that other tests cover one at a time.

// TestCrash_RejectedSegmentHintAndTornNewestSegment (DD 2.4.4, DD 2.4.6,
// DD 2.2.3.6, DD 2.4.5): one Open meets a segment hint that fails its CRC
// and a torn tail in the newest segment. The hint is removed and its
// segment scanned, the tail is cut, nothing else changes, and both repairs
// survive a power loss right after recovery.
func TestCrash_RejectedSegmentHintAndTornNewestSegment(t *testing.T) {
	sim := simfs.New()
	opts := testOptions(limits{})
	h, ids := hintedDir(t, sim, opts)
	require.NotEmpty(t, ids)

	e, err := Open(sim, testDir, opts)
	require.NoError(t, err)
	h.put(t, e, "tail", "last acknowledged write")
	newest, _, ok := e.store.Active()
	require.True(t, ok)
	require.NoError(t, e.Close())
	newestName := storage.SegmentName(newest)
	newestSize := fileSize(t, sim, testDir, newestName)

	damagedHint := storage.SegmentHintName(ids[0])
	flipByte(t, sim, testDir, damagedHint, fileSize(t, sim, testDir, damagedHint)/2)
	appendBytes(t, sim, testDir, newestName, damageByRule(t, "short payload").bytes)

	e = reopen(t, sim, sim, testDir, opts)
	h.check(t, e)
	assert.Equal(t, newestSize, fileSize(t, sim, testDir, newestName), "the torn tail is cut back to the last record")
	assert.Equal(t, segmentHintNames(sealedSegmentIDs(e)...), segmentHintFiles(t, sim, testDir),
		"the rejected hint is replaced by a fresh one")
	require.NoError(t, e.Close())

	sim.Restart(simfs.LoseUnsynced)
	e = reopen(t, sim, sim, testDir, opts)
	h.check(t, e)
	assert.Equal(t, newestSize, fileSize(t, sim, testDir, newestName), "the cut was synced (DD 2.4.5)")
}

// TestCrash_StepAfterRestartThenPowerLoss (DD 2.7.1, DD 2.5.7, DD 2.4.5,
// DD 3.3 scenario 4): a process crash, a recovery, writes that nothing has
// synced yet, a step, more writes, then a power loss. Recovery made the
// first run's writes durable, and the step synced the active segment
// before its commit, so only the writes after the step may be lost, and
// under a power loss with no prefix kept all of them are.
func TestCrash_StepAfterRestartThenPowerLoss(t *testing.T) {
	for _, policy := range []SyncPolicy{SyncInterval, SyncNever} {
		t.Run(policy.String(), func(t *testing.T) {
			sim := simfs.New()
			opts := testOptions(limits{}, withSync(policy))
			h := buildCompactable(t, sim, opts)

			e, err := Open(sim, testDir, opts)
			require.NoError(t, err)
			for i := range 5 {
				h.put(t, e, numKey(i), compactValue(2))
			}
			sim.Crash()
			assert.Error(t, e.Close(), "every handle died in the crash")
			sim.Restart(simfs.KeepAll)

			e, err = Open(sim, testDir, opts)
			require.NoError(t, err)
			h.check(t, e)
			for i := 5; i < 10; i++ {
				h.put(t, e, numKey(i), compactValue(3))
			}
			h.del(t, e, numKey(10))
			ran, err := e.CompactStep(context.Background())
			require.NoError(t, err)
			require.True(t, ran, "the history leaves a window worth a step")

			durable := &history{live: maps.Clone(h.live), gone: maps.Clone(h.gone)}
			for i := range 4 {
				h.put(t, e, "late-"+numKey(i), "after the step")
			}
			sim.Crash()
			assert.Error(t, e.Close(), "every handle died in the crash")
			sim.Restart(simfs.LoseUnsynced)

			e = reopen(t, sim, sim, testDir, opts)
			durable.check(t, e)
		})
	}
}

// TestCrash_SegmentDroppedWhileItsHintIsRenamedThenPowerLoss (DD 2.2.3.5,
// DD 2.4.2, DD 2.7.2): a full merge drops a segment while the hint writer
// is about to rename that segment's hint. The writer then finds its
// segment gone and removes the hint without a directory sync, so a power
// loss brings the hint back without its data file. The next Open removes
// it and trusts nothing from it.
func TestCrash_SegmentDroppedWhileItsHintIsRenamedThenPowerLoss(t *testing.T) {
	sim := simfs.New()
	opts := testOptions(limits{})
	h := buildCompactable(t, sim, opts)
	e, err := Open(sim, testDir, opts)
	require.NoError(t, err)
	hinted := queued(e)
	require.NotEmpty(t, hinted, "Open queued the sealed segments")

	atRename, release := make(chan string), make(chan struct{})
	blockOnHint(sim, simfs.OpRename, func(name string) {
		atRename <- name
		<-release
	})
	written := make(chan struct{})
	go func() {
		defer close(written)
		e.writeSegmentHints(context.Background())
	}()
	tmpName := filepath.Base(<-atRename)
	require.NoError(t, e.Compact(context.Background()))
	close(release)
	<-written

	for _, id := range hinted {
		assert.NotContains(t, mustList(t, sim, testDir), storage.SegmentName(id), "the merge dropped it")
	}
	assert.Empty(t, segmentHintFiles(t, sim, testDir), "no hint outlives its segment")
	assert.NotContains(t, mustList(t, sim, testDir), tmpName)

	sim.Crash()
	assert.Error(t, e.Close(), "every handle died in the crash")
	sim.Restart(simfs.LoseUnsynced)
	require.Contains(t, mustList(t, sim, testDir), strings.TrimSuffix(tmpName, ".tmp"),
		"the unsynced remove of the renamed hint was lost")

	e = reopen(t, sim, sim, testDir, opts)
	h.check(t, e)
	for _, id := range hinted {
		assert.NotContains(t, mustList(t, sim, testDir), storage.SegmentHintName(id))
	}
}

// blockOnHint calls block with the name of the first call of op on a
// .hint.tmp file, before the call runs.
func blockOnHint(sim *simfs.SimFS, op simfs.Op, block func(name string)) {
	var hook func(name string)
	hook = func(name string) {
		if !strings.HasSuffix(name, ".hint.tmp") {
			sim.OnNext(op, hook)
			return
		}
		block(name)
	}
	sim.OnNext(op, hook)
}

// TestCompact_TrustedSegmentHintHidesDamageUntilMerge (DD 2.4.6,
// DD 2.3.2.4, DD 2.5.7; ARCHITECTURE §14): a flipped value byte in a
// hinted sealed segment. Open trusts the hint and never reads the bytes,
// so it succeeds; Get of that key and a full merge both find the damage
// and report ErrCorrupt. The merge leaves no output, drops no input, and
// the engine keeps every other key and its writes.
func TestCompact_TrustedSegmentHintHidesDamageUntilMerge(t *testing.T) {
	sim := simfs.New()
	opts := testOptions(limits{})
	h, ids := hintedDir(t, sim, opts)
	damagedKey := numKey(15) // written once, never overwritten

	e, err := Open(sim, testDir, opts)
	require.NoError(t, err)
	entry, ok := e.keydir.Get([]byte(damagedKey))
	require.True(t, ok)
	require.NoError(t, e.Close())
	require.Contains(t, ids, entry.FileID, "the damaged segment has a hint")
	flipByte(t, sim, testDir, storage.SegmentName(entry.FileID), entry.ValueOffset)

	e = openTest(t, sim, opts)
	_, err = e.Get([]byte(damagedKey))
	requireOnlyEngineError(t, err, ErrCorrupt)
	before := dataFiles(t, sim, testDir)

	err = e.Compact(context.Background())
	requireOnlyEngineError(t, err, ErrCorrupt)
	for _, f := range dataFiles(t, sim, testDir) {
		assert.False(t, strings.HasPrefix(f, "compact_"), "merge output left: %s", f)
	}
	assert.Subset(t, dataFiles(t, sim, testDir), before, "no input was dropped")
	assert.False(t, e.Stats().ReadOnly)
	assert.Zero(t, e.Stats().Compactions)

	delete(h.live, damagedKey)
	for k, v := range h.live {
		assertValue(t, e, k, v)
	}
	require.NoError(t, e.Put([]byte("after"), []byte("1")), "the engine still takes writes")
}

// TestFault_SegmentHintFsyncThenMerges (DD 2.2.3.4, DD 2.7.3, DD 2.3.3.2,
// ARCHITECTURE §5.7): the hint writer's fsync fails, so the engine becomes
// read-only with no caller to tell. A step and a full merge are then
// refused with ErrReadOnly and change no file; Close returns nil; the next
// Open writes every missing hint and loses nothing.
func TestFault_SegmentHintFsyncThenMerges(t *testing.T) {
	sim := simfs.New()
	opts := testOptions(limits{})
	h := buildCompactable(t, sim, opts)
	e, err := Open(sim, testDir, opts)
	require.NoError(t, err)

	sim.FailNth(simfs.OpSync, 1, nil)
	writeSegmentHints(t, e)
	require.False(t, sim.Disarm(simfs.OpSync), "the fault fired")
	require.True(t, e.Stats().ReadOnly)
	before, mark := snapshot(t, sim, testDir), len(sim.Log())

	ran, err := e.CompactStep(context.Background())
	requireOnlyEngineError(t, err, ErrReadOnly)
	assert.False(t, ran)
	requireOnlyEngineError(t, e.Compact(context.Background()), ErrReadOnly)
	assert.Empty(t, sim.Log()[mark:], "no file operation")
	assert.Equal(t, before, snapshot(t, sim, testDir))
	h.check(t, e)
	require.NoError(t, e.Close(), "the damage was already logged")

	e = reopen(t, sim, sim, testDir, opts)
	h.check(t, e)
	assert.Equal(t, segmentHintNames(sealedSegmentIDs(e)...), segmentHintFiles(t, sim, testDir))
	assert.Empty(t, queued(e))
}
