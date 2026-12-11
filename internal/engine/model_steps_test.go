package engine

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"

	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// The steps of DD 3.4 property 1 (TestModel_EngineMatchesModel).

// modelRun is one history: the FS, the engine of the current run and the
// model it must agree with.
type modelRun struct {
	t    *rapid.T
	tb   testing.TB
	fsys *simfs.SimFS
	e    *Engine
	tick *manualTicker // nil unless the run uses SyncInterval
	m    *engineModel
}

// allOps is every operation a step may arm a fault on.
var allOps = []simfs.Op{
	simfs.OpCreate, simfs.OpOpen, simfs.OpRemove, simfs.OpRename, simfs.OpList, simfs.OpMkdirAll,
	simfs.OpSyncDir, simfs.OpLock, simfs.OpWrite, simfs.OpReadAt, simfs.OpSync, simfs.OpTruncate,
	simfs.OpSize, simfs.OpClose,
}

// disarmAll removes every fault and the quota.
func (r *modelRun) disarmAll() {
	for _, op := range allOps {
		r.fsys.Disarm(op)
	}
	r.fsys.SetQuota(simfs.NoQuota)
}

// disarmFired removes the faults armed on ops, and the quota, and reports
// which of them fired. Every op in ops must have been armed.
func (r *modelRun) disarmFired(ops []simfs.Op) map[simfs.Op]bool {
	fired := make(map[simfs.Op]bool)
	for _, op := range ops {
		fired[op] = !r.fsys.Disarm(op)
	}
	r.fsys.SetQuota(simfs.NoQuota)
	return fired
}

// drawOptions draws a run's sync policy, segment size and limits. Limits
// apply only to Put (DD 2.8.2), so lowering them never hides old data.
func (r *modelRun) drawOptions() Options {
	opts := testOptions(limits{})
	opts.Sync = SyncPolicy(rapid.IntRange(0, int(SyncNever)).Draw(r.t, "sync"))
	opts.MaxSegmentSize = rapid.Int64Range(256, testSegmentSize).Draw(r.t, "segment size")
	switch rapid.IntRange(0, 3).Draw(r.t, "value limit") {
	case 1:
		opts.MaxValueSize = rapid.Uint32Range(1, 2000).Draw(r.t, "small value limit")
	case 2:
		opts.MaxValueSize = 2 << 20 // raised: values above 1 MiB fit
	}
	if rapid.IntRange(0, 9).Draw(r.t, "key limit") == 0 {
		opts.MaxKeySize = 1 // below every key: each Put is refused
	}
	r.tick = nil
	if opts.Sync == SyncInterval {
		r.tick = newManualTicker()
		r.tick.install(&opts)
	}
	return opts
}

// openOps are the operations an Open may fail in.
var openOps = []simfs.Op{
	simfs.OpMkdirAll, simfs.OpLock, simfs.OpList, simfs.OpOpen, simfs.OpReadAt, simfs.OpSize,
	simfs.OpRemove, simfs.OpTruncate, simfs.OpSync, simfs.OpSyncDir, simfs.OpCreate,
}

// open starts the next run, sometimes after an Open that failed on an
// injected fault, and checks recovery against the model.
func (r *modelRun) open(powerLoss bool) {
	opts := r.drawOptions()
	r.e = nil
	if rapid.IntRange(0, 3).Draw(r.t, "faulty open") == 0 {
		checkReplayBothWays(r.tb, r.fsys, testDir, opts)
		before := snapshot(r.tb, r.fsys, testDir)
		op := rapid.SampledFrom(openOps).Draw(r.t, "open fault op")
		r.fsys.FailNth(op, rapid.IntRange(1, 4).Draw(r.t, "open fault call"), nil)
		e, err := Open(r.fsys, testDir, opts)
		r.disarmAll()
		if err == nil {
			r.e = e
			r.checkOpened(before)
		}
	}
	if r.e == nil {
		checkReplayBothWays(r.tb, r.fsys, testDir, opts)
		before := snapshot(r.tb, r.fsys, testDir)
		e, err := Open(r.fsys, testDir, opts)
		require.NoError(r.t, err)
		r.e = e
		r.checkOpened(before)
	}
	r.m.recover(r.t, engineState(r.t, r.e), powerLoss)
	r.m.readOnly = r.e.Stats().ReadOnly
	checkModel(r.t, r.e, r.m)
}

// checkOpened runs the post-recovery checks of ARCHITECTURE §13.
func (r *modelRun) checkOpened(before map[string]string) {
	checkInvariants(r.tb, r.fsys, testDir, r.e)
	checkCounters(r.tb, r.fsys, testDir, r.e)
	checkRemovedRanges(r.tb, before, snapshot(r.tb, r.fsys, testDir))
	checkSynced(r.tb, r.fsys, r.fsys, testDir)
	checkReadOnlyOwner(r.tb, r.e)
}

// steps runs a run's random steps, checking the model after each. It
// reports whether the run ended in a crash.
func (r *modelRun) steps() (crashed bool) {
	// rapid favors small draws; at least 8 steps make every run roll and
	// overwrite. Shrinking still cuts a failing run short at its crash step.
	n := rapid.IntRange(8, 40).Draw(r.t, "steps")
	// The weights: writes are most steps; each run-ending crash is 1 in 40,
	// so a run usually gets well past its first roll before one.
	for range n {
		switch k := rapid.IntRange(0, 39).Draw(r.t, "step"); {
		case k < 18:
			r.write(noFault)
		case k < 20:
			r.segmentHints(k == 19)
		case k < 23:
			r.doTick(false)
		case k < 27:
			r.compact(k >= 25, false) // a full merge or a step
		case k < 31:
			r.write(r.drawWriteFault())
		case k < 33:
			r.compact(k == 32, true)
		case k < 35:
			r.faultyGet()
		case k < 37:
			r.doTick(true)
		case k == 37:
			r.tear()
			return true
		case k == 38:
			r.crashCompaction()
			return true
		default:
			r.fsys.Crash() // between two operations
			return true
		}
		checkModel(r.t, r.e, r.m)
	}
	return false
}

// drawKey draws one of the model's keys.
func (r *modelRun) drawKey() string {
	return fmt.Sprintf("k%d", rapid.IntRange(0, propKeys-1).Draw(r.t, "key"))
}

// drawValue draws a value: empty, small, about a segment or larger, or
// above 1 MiB (which only a raised limit admits). Large values are a cheap
// pattern rather than drawn bytes.
func (r *modelRun) drawValue() []byte {
	seg := r.e.opts.MaxSegmentSize
	var n int64
	switch c := rapid.IntRange(0, 19).Draw(r.t, "value class"); {
	case c == 0:
		return []byte{}
	case c < 15:
		return rapid.SliceOfN(rapid.Byte(), 1, 100).Draw(r.t, "value")
	case c < 19:
		n = rapid.Int64Range(seg/2, 2*seg).Draw(r.t, "segment-sized value")
	default:
		n = rapid.Int64Range(1<<20+1, 1<<20+4096).Draw(r.t, "huge value")
	}
	v := make([]byte, n)
	seed := rapid.Byte().Draw(r.t, "value pattern")
	for i := range v {
		v[i] = seed + byte(i%251)
	}
	return v
}

// refusal is the error a write gets before it reaches the log, in the
// precedence of DD 2.3.3.2, or nil if it is appended.
func (r *modelRun) refusal(key string, value []byte, del bool) error {
	switch _, live := r.m.cur()[key]; {
	case !del && uint64(len(key)) > uint64(r.e.opts.MaxKeySize):
		return ErrKeyTooLarge
	case !del && uint64(len(value)) > uint64(r.e.opts.MaxValueSize):
		return ErrValueTooLarge
	case r.m.readOnly:
		return ErrReadOnly
	case del && !live:
		return ErrKeyNotFound
	}
	return nil
}

// noteRoll moves the durability point if the active segment changed since
// before: a roll syncs the sealed segment first (DD 2.7.2), so every state
// up to upTo is durable.
func (r *modelRun) noteRoll(before uint32, upTo int) {
	if activeID(r.tb, r.e) != before {
		r.m.durable = max(r.m.durable, upTo)
	}
}

// compact runs Compact or CompactStep, with a fault or a quota cut if
// faulty. A merge never changes what Get returns (DD 2.5).
func (r *modelRun) compact(step, faulty bool) {
	var armed []simfs.Op
	quota := false
	if faulty {
		armed, quota = r.armCompactFault()
	}
	before, upTo := activeID(r.tb, r.e), r.m.last()
	ran, err := r.runCompact(step)
	r.disarmFired(armed)
	if r.m.readOnly {
		requireOnlyEngineError(r.tb, err, ErrReadOnly)
		return
	}
	r.noteRoll(before, upTo)
	if err == nil {
		if ran {
			r.m.compactions++
		}
		return
	}
	require.True(r.t, faulty, "a merge without a fault failed: %v", err)
	readOnly := r.e.Stats().ReadOnly
	switch {
	case errors.Is(err, ErrNoSpace):
		require.True(r.t, quota, "ErrNoSpace without a quota: %v", err)
		require.False(r.t, readOnly, "a merge that ran out of space is undone and the engine stays writable")
	case readOnly:
		requireOnlyEngineError(r.tb, err, ErrReadOnly)
	default:
		// An injected I/O failure: the catch-all of DD 2.3.3.4.
		requireOnlyEngineError(r.tb, err, ErrIO)
	}
	r.m.readOnly = readOnly
}

func (r *modelRun) runCompact(step bool) (bool, error) {
	if step {
		return r.e.CompactStep(context.Background())
	}
	return true, r.e.Compact(context.Background())
}

// compactFaultOps are the operations a faulty merge may fail in.
var compactFaultOps = []simfs.Op{
	simfs.OpCreate, simfs.OpWrite, simfs.OpReadAt, simfs.OpSync, simfs.OpRename,
	simfs.OpSyncDir, simfs.OpRemove, simfs.OpOpen, simfs.OpClose,
}

// armCompactFault arms the nth call of a drawn operation to fail, or a
// quota a little above the bytes in use.
func (r *modelRun) armCompactFault() (armed []simfs.Op, quota bool) {
	if rapid.IntRange(0, 4).Draw(r.t, "merge quota") == 0 {
		r.fsys.SetQuota(usedBytes(r.tb, r.fsys) + rapid.Int64Range(0, 512).Draw(r.t, "quota slack"))
		return nil, true
	}
	op := rapid.SampledFrom(compactFaultOps).Draw(r.t, "merge fault op")
	r.fsys.FailNth(op, rapid.IntRange(1, 6).Draw(r.t, "merge fault call"), nil)
	return []simfs.Op{op}, false
}

// usedBytes is what the quota counts: the size of every file in testDir.
func usedBytes(tb testing.TB, fsys *simfs.SimFS) int64 {
	tb.Helper()
	var total int64
	for _, name := range mustList(tb, fsys, testDir) {
		total += fileSize(tb, fsys, testDir, name)
	}
	return total
}

// faultyGet fails the next read: a live key reports the I/O error as
// ErrCorrupt (DD 2.3.3.4), a missing one is not read at all.
func (r *modelRun) faultyGet() {
	key := r.drawKey()
	r.fsys.FailNth(simfs.OpReadAt, 1, nil)
	_, err := r.e.Get([]byte(key))
	fired := r.disarmFired([]simfs.Op{simfs.OpReadAt})[simfs.OpReadAt]
	if _, live := r.m.cur()[key]; !live {
		requireOnlyEngineError(r.tb, err, ErrKeyNotFound)
		require.False(r.t, fired, "Get of a missing key read the disk")
		return
	}
	requireTranslatedIO(r.tb, err, simfs.ErrInjected)
}

// hintWriterOps are the calls the segment hint writer makes (DD 2.2.3).
var hintWriterOps = []simfs.Op{
	simfs.OpReadAt, simfs.OpCreate, simfs.OpWrite, simfs.OpSync, simfs.OpClose, simfs.OpRename, simfs.OpSyncDir,
}

// segmentHints runs the segment hint writer over every queued segment, as
// the background writer would, failing one of its calls if faulty. A hint
// never changes the data (DD 2.2.3.4), so the model only learns whether a
// failed fsync made the engine read-only (DD 2.7.3). A read-only engine
// writes no hint, so its fault never fires.
func (r *modelRun) segmentHints(faulty bool) {
	if !faulty {
		writeSegmentHints(r.tb, r.e)
		return
	}
	op := rapid.SampledFrom(hintWriterOps).Draw(r.t, "hint fault op")
	r.fsys.FailNth(op, 1, nil)
	writeSegmentHints(r.tb, r.e)
	fired := r.disarmFired([]simfs.Op{op})[op]
	if fired && (op == simfs.OpSync || op == simfs.OpSyncDir) {
		r.m.readOnly = true
	}
}

// doTick delivers one interval tick, failing its fsync if faulty. A
// successful tick is a durability point; a failed one makes the engine
// read-only (DD 2.7.3). Runs with another policy have no ticker.
func (r *modelRun) doTick(faulty bool) {
	if r.tick == nil {
		return
	}
	if faulty {
		r.fsys.FailNth(simfs.OpSync, 1, nil)
	}
	r.tick.tick()
	fired := faulty && r.disarmFired([]simfs.Op{simfs.OpSync})[simfs.OpSync]
	switch {
	case r.m.readOnly:
		require.False(r.t, fired, "a read-only engine does not sync")
	case fired:
		r.m.readOnly = true
	default:
		r.m.markDurable()
	}
}
