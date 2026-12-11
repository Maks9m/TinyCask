package engine

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"

	"github.com/Maks9m/TinyCask/internal/index"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// propKeyDir returns the KeyDir entries of every key the properties use,
// plus liveBytes.
func propKeyDir(e *Engine) (map[string]index.Entry, int64) {
	out := make(map[string]index.Entry)
	for i := range propKeys {
		key := fmt.Sprintf("k%d", i)
		if entry, ok := e.keydir.Get([]byte(key)); ok {
			out[key] = entry
		}
	}
	return out, e.liveBytes.Load()
}

// TestProperty_HintKeyDirEqualsFullScan is DD 3.4 property 7 (DD 2.2.2,
// DD 2.2.3, DD 2.4.6): on random histories of PUT, DELETE, full merges and
// merges of random windows over several runs (so several outputs, some
// holding tombstones), with segment hints written at random points (so
// some merges drop hinted segments), the KeyDir and file counters Open
// builds from hint files of both kinds equal the ones a full scan builds
// (option ignoreHints), and Get agrees with the model. Some runs flip a
// random byte of a hint of either kind first, which must reject it and
// still give the same KeyDir. The crash at every step of hint writing is
// TestCrash_InterruptedCompaction and TestCrash_SegmentHintWrite.
func TestProperty_HintKeyDirEqualsFullScan(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		tb := rapidTB{TB: t, rt: rt}
		fsys := simfs.New()
		opts := propOptions(rt)
		var ops []propOp
		runs := rapid.IntRange(1, 4).Draw(rt, "runs")
		for run := range runs {
			e, err := Open(fsys, testDir, opts)
			require.NoError(rt, err)
			ops = append(ops, drawHistory(rt, e)...)
			if rapid.Bool().Draw(rt, "segment hints before the merge") {
				writeSegmentHints(tb, e) // the merge then drops hinted inputs
			}
			switch rapid.IntRange(0, 2).Draw(rt, "merge") {
			case 1:
				require.NoError(rt, e.Compact(context.Background()), "run %d", run)
			case 2:
				forceRoll(tb, e)
				if ids := drawWindowIDs(rt, e); ids != nil {
					_, err = mergeWindow(e, ids...)
					require.NoError(rt, err, "run %d: window %v", run, ids)
				}
			}
			if rapid.Bool().Draw(rt, "segment hints after the merge") {
				writeSegmentHints(tb, e)
			}
			require.NoError(rt, e.Close())
			hints := append(hintFiles(tb, fsys, testDir), segmentHintFiles(tb, fsys, testDir)...)
			if len(hints) > 0 && rapid.Bool().Draw(rt, "damage hint") {
				hint := hints[rapid.IntRange(0, len(hints)-1).Draw(rt, "damaged hint")]
				size := int64(len(readFile(tb, fsys, filepath.Join(testDir, hint))))
				flipByte(tb, fsys, testDir, hint, drawIndex(rt, size, "hint byte"))
			}
			checkHintAgainstScan(rt, tb, fsys, opts, replay(ops))
		}
	})
}

// checkHintAgainstScan opens dir normally, then with ignoreHints, and
// requires the same KeyDir and liveBytes, and the model's values.
func checkHintAgainstScan(rt *rapid.T, tb testing.TB, fsys *simfs.SimFS, opts Options, model map[string][]byte) {
	e := reopenOnce(tb, fsys, opts)
	fromHints, liveFromHints := propKeyDir(e)
	countersFromHints := e.files.snapshot()
	for i := range propKeys {
		key := fmt.Sprintf("k%d", i)
		got, err := e.Get([]byte(key))
		if want, live := model[key]; live {
			require.NoError(rt, err, key)
			require.True(rt, bytes.Equal(want, got), key)
		} else {
			require.ErrorIs(rt, err, ErrKeyNotFound, key)
		}
	}
	require.NoError(rt, e.Close())

	scanOpts := opts
	scanOpts.ignoreHints = true
	e = reopenOnce(tb, fsys, scanOpts)
	fromScan, liveFromScan := propKeyDir(e)
	countersFromScan := e.files.snapshot()
	require.NoError(rt, e.Close())
	require.Equal(rt, fromScan, fromHints, "KeyDir from hints vs full scan")
	require.Equal(rt, liveFromScan, liveFromHints, "liveBytes from hints vs full scan")
	// The first reopen leaves its empty active segment behind for the second
	// to replay: an all-zero counter is the same as none.
	require.Equal(rt, nonZeroCounters(countersFromScan), nonZeroCounters(countersFromHints),
		"file counters from hints vs full scan (DD 2.5)")
}

// nonZeroCounters drops all-zero counters, which counterSet.of would create
// anyway.
func nonZeroCounters(m map[uint32]fileCounters) map[uint32]fileCounters {
	out := make(map[uint32]fileCounters, len(m))
	for id, c := range m {
		if c != (fileCounters{}) {
			out[id] = c
		}
	}
	return out
}

// reopenOnce is reopen without the cleanup, for loops that close the
// engine themselves.
func reopenOnce(tb testing.TB, fsys *simfs.SimFS, opts Options) *Engine {
	tb.Helper()
	before := snapshot(tb, fsys, testDir)
	e, err := Open(fsys, testDir, opts)
	require.NoError(tb, err)
	checkInvariants(tb, fsys, testDir, e)
	checkRemovedRanges(tb, before, snapshot(tb, fsys, testDir))
	checkSynced(tb, fsys, fsys, testDir)
	checkReadOnlyOwner(tb, e)
	return e
}
