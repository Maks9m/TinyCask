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

// TestProperty_HintKeyDirEqualsFullScan is DD 3.4 property 7: on random
// histories of PUT, DELETE and compactions over several runs, the KeyDir
// Open builds from hint files equals the one a full scan builds (option
// ignoreHints), and Get agrees with the model. Some runs flip a random byte
// of the hint first, which must reject it and still give the same KeyDir.
// The crash at every step of hint writing is TestCrash_InterruptedCompaction.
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
			if rapid.Bool().Draw(rt, "compact") {
				require.NoError(rt, e.Compact(context.Background()), "run %d", run)
			}
			require.NoError(rt, e.Close())
			if hints := hintFiles(tb, fsys, testDir); len(hints) > 0 && rapid.Bool().Draw(rt, "damage hint") {
				size := int64(len(readFile(tb, fsys, filepath.Join(testDir, hints[0]))))
				flipByte(tb, fsys, testDir, hints[0], drawIndex(rt, size, "hint byte"))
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
	require.NoError(rt, e.Close())
	require.Equal(rt, fromScan, fromHints, "KeyDir from hints vs full scan")
	require.Equal(rt, liveFromScan, liveFromHints, "liveBytes from hints vs full scan")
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
