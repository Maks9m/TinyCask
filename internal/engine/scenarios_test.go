package engine

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// TestEngine_GetDetectsBitRotInValue (DD 2.3.2.4; catches sabotage 15): a
// flipped byte inside a stored value fails the CRC on every read.
func TestEngine_GetDetectsBitRotInValue(t *testing.T) {
	e, fsys := openSim(t)
	require.NoError(t, e.Put([]byte("k"), []byte("value")))
	require.NoError(t, e.Put([]byte("other"), []byte("fine")))
	flipByte(t, fsys, testDir, storage.SegmentName(1), recordSize("k", "value")-1)

	_, err := e.Get([]byte("k"))
	requireOnlyEngineError(t, err, ErrCorrupt)
	require.ErrorIs(t, err, storage.ErrCorrupt)
	assertValue(t, e, "other", "fine")
}

// TestEngine_GetDetectsBitRotInSealedSegment (DD 2.3.2.4): the CRC is
// checked on every read, not only in the active segment. A flipped byte in
// a value of sealed segment 1 makes Get of that key ErrCorrupt; a key in
// the active segment still reads.
func TestEngine_GetDetectsBitRotInSealedSegment(t *testing.T) {
	e, fsys := openSim(t)
	require.NoError(t, e.Put([]byte("k"), []byte("value")))
	forceRoll(t, e)
	require.NoError(t, e.Put([]byte("other"), []byte("fine")))
	require.Equal(t, uint32(2), activeID(t, e), "k is in the sealed segment 1")
	flipByte(t, fsys, testDir, storage.SegmentName(1), recordSize("k", "value")-1)

	_, err := e.Get([]byte("k"))
	requireOnlyEngineError(t, err, ErrCorrupt)
	require.ErrorIs(t, err, storage.ErrCorrupt)
	assertValue(t, e, "other", "fine")
}

// TestCompact_DamagedSealedFileFailsMerge (DD 2.3.2.4, DD 2.5.6): a merge
// that copies a value whose CRC fails stops with ErrCorrupt before its
// output is renamed. No output is left, the engine stays writable, Get of
// the damaged key still reports ErrCorrupt and the other keys still read,
// for a full merge and for a step.
func TestCompact_DamagedSealedFileFailsMerge(t *testing.T) {
	modes := map[string]func(*Engine) error{
		"Compact": func(e *Engine) error { return e.Compact(context.Background()) },
		"CompactStep": func(e *Engine) error {
			ran, err := e.CompactStep(context.Background())
			if !ran {
				return fmt.Errorf("test: no step ran: %w", err)
			}
			return err
		},
	}
	for name, merge := range modes {
		t.Run(name, func(t *testing.T) {
			e, fsys := openSim(t)
			require.NoError(t, e.Put([]byte("k"), []byte("value"))) // seg 1, first record
			for range 3 {                                           // stale PUTs of x: segment 1 is mostly garbage, a step's window
				require.NoError(t, e.Put([]byte("x"), []byte(strings.Repeat("g", 100))))
			}
			require.NoError(t, e.Put([]byte("x"), []byte("2")))
			forceRoll(t, e)
			require.NoError(t, e.Put([]byte("y"), []byte("1")))
			flipByte(t, fsys, testDir, storage.SegmentName(1), recordSize("k", "value")-1)
			before := dataFiles(t, fsys, testDir)

			err := merge(e)
			requireOnlyEngineError(t, err, ErrCorrupt)
			require.ErrorIs(t, err, storage.ErrCorrupt)

			for _, f := range dataFiles(t, fsys, testDir) {
				assert.False(t, strings.HasPrefix(f, "compact_"), "merge output left: %s", f)
			}
			assert.Subset(t, dataFiles(t, fsys, testDir), before, "no input was dropped")
			assert.False(t, e.Stats().ReadOnly)
			assert.Zero(t, e.Stats().Compactions)
			_, err = e.Get([]byte("k"))
			requireOnlyEngineError(t, err, ErrCorrupt)
			assertValue(t, e, "x", "2")
			assertValue(t, e, "y", "1")
			require.NoError(t, e.Put([]byte("z"), []byte("1")), "the engine still takes writes")
		})
	}
}

// TestCrash_TornTombstoneKeepsOldValue (DD 2.4.4, DD 2.3.1.7): a Delete torn
// by a crash leaves a torn tail that recovery cuts, so the value the
// tombstone was meant to remove is back after the restart. The Put was
// acknowledged under SyncAlways, so it survives a power loss too.
func TestCrash_TornTombstoneKeepsOldValue(t *testing.T) {
	modes := []struct {
		name string
		mode simfs.RestartMode
	}{
		{"process crash", simfs.KeepAll},
		{"power loss", simfs.LoseUnsynced},
	}
	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			fsys := simfs.New()
			opts := testOptions(limits{})
			opts.Sync = SyncAlways
			e, err := Open(fsys, testDir, opts)
			require.NoError(t, err)
			require.NoError(t, e.Put([]byte("k"), []byte("old")))
			require.NoError(t, e.Put([]byte("other"), []byte("v")))

			fsys.TearAt(fsys.BytesWritten() + storage.HeaderSize/2)
			err = e.Delete([]byte("k"))
			requireOnlyEngineError(t, err, ErrReadOnly)
			require.ErrorIs(t, err, simfs.ErrCrashed)
			_, live := e.keydir.Get([]byte("k")) // reads fail on a crashed FS
			assert.True(t, live, "KeyDir never saw the tombstone")
			require.Error(t, e.Close(), "every handle died in the crash")

			fsys.Restart(m.mode)
			e = reopen(t, fsys, fsys, testDir, opts)
			assertValue(t, e, "k", "old")
			assertValue(t, e, "other", "v")
			assert.Zero(t, countRecords(t, fsys, testDir, "k", storage.TypeDelete), "the torn tombstone was cut")
		})
	}
}

// TestClose_RacesGetAndPut (ARCHITECTURE §5.7): calls racing Close return
// their normal result or ErrClosed, nothing else. Every Put that returned
// nil is on disk after reopen; a Put that got ErrClosed wrote nothing.
func TestClose_RacesGetAndPut(t *testing.T) {
	const putters, getters, warmup = 4, 4, 20
	fsys := simfs.New()
	opts := testOptions(limits{})
	e, err := Open(fsys, testDir, opts)
	require.NoError(t, err)
	for p := range putters {
		require.NoError(t, e.Put(fmt.Appendf(nil, "p%d", p), []byte("v-0")))
	}

	var warm, wg sync.WaitGroup
	warm.Add(putters + getters)
	acked := make([]int, putters) // last acknowledged round per putter
	for p := range putters {
		wg.Go(func() {
			key := fmt.Appendf(nil, "p%d", p)
			for i := 1; ; i++ {
				if i == warmup {
					warm.Done()
				}
				err := e.Put(key, fmt.Appendf(nil, "v-%d", i))
				if err != nil {
					assertOnlyEngineError(t, err, ErrClosed)
					return
				}
				acked[p] = i
			}
		})
	}
	for g := range getters {
		wg.Go(func() {
			key := fmt.Appendf(nil, "p%d", g%putters)
			for i := 1; ; i++ {
				if i == warmup {
					warm.Done()
				}
				v, err := e.Get(key)
				if err != nil {
					assertOnlyEngineError(t, err, ErrClosed)
					return
				}
				assert.True(t, strings.HasPrefix(string(v), "v-"), "got %q", v)
			}
		})
	}
	warm.Wait()
	require.NoError(t, e.Close())
	wg.Wait()

	e2 := reopen(t, fsys, fsys, testDir, opts)
	for p := range putters {
		assertValue(t, e2, fmt.Sprintf("p%d", p), fmt.Sprintf("v-%d", acked[p]))
	}
}

// TestEngine_StatsCountsFiles (DD 2.8.4): Segments counts seg_ files,
// DataFiles adds compaction outputs; both keep their final values after
// Close.
func TestEngine_StatsCountsFiles(t *testing.T) {
	fsys := simfs.New()
	writeDataFile(t, fsys, testDir, compact(1, 4, 5).String(), true, putRec("a", "1"))
	writeDataFile(t, fsys, testDir, storage.SegmentName(6), true, putRec("b", "2"))
	e, err := Open(fsys, testDir, testOptions(limits{}))
	require.NoError(t, err)

	st := e.Stats()
	assert.Equal(t, 2, st.Segments, "seg 6 and the new active 7")
	assert.Equal(t, 3, st.DataFiles)

	fillFirstSegment(t, e)                              // fills 7
	require.NoError(t, e.Put([]byte("c"), []byte("3"))) // rolls to 8
	st = e.Stats()
	assert.Equal(t, 3, st.Segments)
	assert.Equal(t, 4, st.DataFiles)
	assert.Len(t, dataFiles(t, fsys, testDir), st.DataFiles)

	require.NoError(t, e.Close())
	assert.Equal(t, st.Segments, e.Stats().Segments, "final values after Close")
	assert.Equal(t, st.DataFiles, e.Stats().DataFiles)
}

// TestEngine_SameKeyWritersMatchLog (DD 2.3.1.5, DD 3.2; catches sabotage 12 in most
// runs, as a backstop to TestHook_AfterAppendSameKeyPuts): writers walk the
// same keys in step, so the writes of every key race. KeyDir must point at
// each key's last record in the log, and a restart must give the same state.
func TestEngine_SameKeyWritersMatchLog(t *testing.T) {
	const writers, keys, rounds = 8, 64, 3
	fsys := simfs.New()
	opts := testOptions(limits{})
	e, err := Open(fsys, testDir, opts)
	require.NoError(t, err)

	start := make(chan struct{})
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			<-start
			for r := range rounds {
				for k := range keys {
					assert.NoError(t, e.Put([]byte(numKey(k)), fmt.Appendf(nil, "w%d-r%d", w, r)))
				}
			}
		})
	}
	close(start)
	wg.Wait()

	checkInvariants(t, fsys, testDir, e) // every entry is its key's last record
	before := make(map[string]string, keys)
	for k := range keys {
		v, err := e.Get([]byte(numKey(k)))
		require.NoError(t, err)
		assert.True(t, strings.HasSuffix(string(v), fmt.Sprintf("-r%d", rounds-1)),
			"key %d ends at a last-round write, got %q", k, v)
		before[numKey(k)] = string(v)
	}
	require.NoError(t, e.Close())

	e2 := reopen(t, fsys, fsys, testDir, opts)
	for k, v := range before {
		assertValue(t, e2, k, v)
	}
}
