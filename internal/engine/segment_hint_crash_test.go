package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Faults and crashes in the segment hint writer (DD 2.2.3.4, DD 2.7.3,
// DD 3.3, DD 3.4 property 7).

// rolledHistory opens a fresh directory, writes a history across several
// rolls (a tombstone and an overwrite included) and leaves the engine open
// with the sealed segments queued for the hint writer.
func rolledHistory(tb testing.TB, sim *simfs.SimFS, opts Options) (*Engine, *history) {
	tb.Helper()
	e, err := Open(sim, testDir, opts)
	require.NoError(tb, err)
	h := newHistory()
	h.put(tb, e, "a", "1")
	h.put(tb, e, "b", "1")
	forceRoll(tb, e)
	h.del(tb, e, "a")
	h.put(tb, e, "b", "2")
	forceRoll(tb, e)
	h.put(tb, e, "c", "3")
	require.Equal(tb, []uint32{1, 2}, queued(e))
	return e, h
}

// The hint writer's two log messages (DD 2.2.3.4).
const (
	msgSegmentHintNotWritten = "engine: segment hint not written, the next Open scans the segment"
	msgSegmentHintReadOnly   = "engine: segment hint fsync failed, the engine is read-only"
)

// TestSegmentHint_WriterLogsOnlyFailures (DD 2.2.3.4): a hint that is
// written, or abandoned because Close canceled the writer, logs nothing.
// Only a failure is reported, and TestFault_SegmentHintWriter checks that.
func TestSegmentHint_WriterLogsOnlyFailures(t *testing.T) {
	sim := simfs.New()
	opts := testOptions(limits{})
	logs := newLogRecorder()
	opts.Logger = logs.logger()
	e, h := rolledHistory(t, sim, opts)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	e.writeSegmentHint(canceled, 1)
	writeSegmentHints(t, e)
	assert.Equal(t, segmentHintNames(1, 2), segmentHintFiles(t, sim, testDir))
	assert.False(t, logs.has(msgSegmentHintNotWritten), "nothing failed")
	assert.False(t, logs.has(msgSegmentHintReadOnly), "nothing failed")
	h.check(t, e)
}

// TestFault_SegmentHintWriter (DD 2.2.3.4, DD 2.7.3): whichever call of
// the hint writer fails (the segment read, the .tmp's create, write, sync,
// close, its rename or the directory sync), no data file changes, every
// value still reads back, and no .hint.tmp is left. A failed fsync makes
// the engine read-only; any other failure leaves it writable. The next
// Open trusts only a whole hint and scans the segment otherwise.
func TestFault_SegmentHintWriter(t *testing.T) {
	cases := []struct {
		op       simfs.Op
		readOnly bool
	}{
		{simfs.OpReadAt, false},
		{simfs.OpCreate, false},
		{simfs.OpWrite, false},
		{simfs.OpSync, true},
		{simfs.OpClose, false},
		{simfs.OpRename, false},
		{simfs.OpSyncDir, true},
	}
	for _, c := range cases {
		t.Run(string(c.op), func(t *testing.T) {
			sim := simfs.New()
			opts := testOptions(limits{})
			logs := newLogRecorder()
			opts.Logger = logs.logger()
			e, h := rolledHistory(t, sim, opts)
			data := snapshotData(t, sim)

			sim.FailNth(c.op, 1, nil)
			writeSegmentHints(t, e)
			require.False(t, sim.Disarm(c.op), "the fault fired")
			assert.Equal(t, data, snapshotData(t, sim), "no data file changed")
			assert.Equal(t, c.readOnly, e.Stats().ReadOnly)
			// The writer has no caller: the log is the only report (DD 2.2.3.4).
			assert.Equal(t, c.readOnly, logs.has(msgSegmentHintReadOnly))
			assert.Equal(t, !c.readOnly, logs.has(msgSegmentHintNotWritten))
			checkReadOnlyOwner(t, e)
			h.check(t, e)
			for _, name := range mustList(t, sim, testDir) {
				assert.False(t, strings.HasSuffix(name, ".hint.tmp"), "%s left behind", name)
			}
			if !c.readOnly {
				h.put(t, e, "d", "4")
			}
			closeErr := e.Close()
			if !c.readOnly {
				require.NoError(t, closeErr)
			}

			e = reopen(t, sim, sim, testDir, opts)
			h.check(t, e)
			assert.Equal(t, segmentHintNames(sealedSegmentIDs(e)...), segmentHintFiles(t, sim, testDir),
				"the next run writes every hint that is missing")
		})
	}
}

// snapshotData returns the contents of every data file.
func snapshotData(tb testing.TB, sim *simfs.SimFS) map[string]string {
	tb.Helper()
	out := snapshot(tb, sim, testDir)
	for base := range out {
		if name, ok, err := storage.ParseFileName(base); err != nil || !ok || !name.Readable() {
			delete(out, base)
		}
	}
	return out
}

// TestCrash_SegmentHintWrite (DD 3.3 scenarios 2 and 4, DD 2.2.3.3,
// DD 2.7.2, DD 3.4 property 7): a crash before every call the hint writer
// makes, and in the middle of every write, restarted three ways (process
// crash, power loss, power loss after a completed restart). The recovered
// engine equals the history, and every reopen check passes, including the
// replay with and without hints.
func TestCrash_SegmentHintWrite(t *testing.T) {
	// SyncAlways: every write of the history is durable, so even a power
	// loss must give it back whole (DD 2.7.1).
	hintCrashOptions := func() Options {
		opts := testOptions(limits{})
		opts.Sync = SyncAlways
		return opts
	}
	setup := func(t *testing.T, sim *simfs.SimFS, _ Options) (*Engine, *history) {
		return rolledHistory(t, sim, hintCrashOptions())
	}
	points := hintWritePoints(t, setup)
	for i := 0; i <= len(points); i++ {
		name := "after the hints"
		if i < len(points) {
			name = points[i].String()
		}
		for _, mode := range restartModes() {
			t.Run(name+"/"+mode.name, func(t *testing.T) {
				sim := simfs.New()
				opts := hintCrashOptions()
				e, h := setup(t, sim, opts)
				if i < len(points) {
					fired := armCrash(t, sim, points[i])
					writeSegmentHints(t, e)
					require.True(t, fired(), "the crash point was reached")
					require.True(t, sim.Crashed())
				} else {
					writeSegmentHints(t, e)
					sim.Crash()
				}
				assert.Error(t, e.Close(), "every handle died in the crash")

				mode.restart(t, sim, opts, h)
				e = reopen(t, sim, sim, testDir, opts)
				h.check(t, e)
			})
		}
	}
}

// hintWritePoints runs the hint writer once on setup's directory and
// returns a crash point before each call it logged, plus a torn variant of
// every write, as crashPoints does for a merge.
func hintWritePoints(t *testing.T, setup func(*testing.T, *simfs.SimFS, Options) (*Engine, *history)) []crashPoint {
	t.Helper()
	sim := simfs.New()
	e, _ := setup(t, sim, testOptions(limits{}))
	mark := len(sim.Log())
	writeSegmentHints(t, e)
	ops := sim.Log()[mark:]
	require.NoError(t, e.Close())

	seen := make(map[string]int)
	var points []crashPoint
	steps := make(map[simfs.Op]bool)
	for _, entry := range ops {
		fields := strings.Fields(entry)
		seen[fields[0]+" "+fields[1]]++
		p := crashPoint{op: simfs.Op(fields[0]), n: seen[fields[0]+" "+fields[1]], base: fields[1]}
		points = append(points, p)
		steps[p.op] = true
		if p.op == simfs.OpWrite {
			p.torn = true
			points = append(points, p)
		}
	}
	for _, op := range []simfs.Op{simfs.OpCreate, simfs.OpWrite, simfs.OpSync, simfs.OpClose, simfs.OpRename, simfs.OpSyncDir} {
		require.True(t, steps[op], "no crash point at %s of a hint", op)
	}
	return points
}
