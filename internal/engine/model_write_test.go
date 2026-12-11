package engine

import (
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"

	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// The write, tear and crash steps of DD 3.4 property 1.

// writeFault is the fault a write step arms before its Put or Delete.
type writeFault int

const (
	noFault                   writeFault = iota
	faultWrite                           // the write fails before any byte lands
	faultShortWrite                      // part of the frame lands, then the write fails
	faultShortWriteNoTruncate            // a short write whose truncate fails too
	faultSync                            // the next fsync fails (the batch's, or a roll's)
	faultCreate                          // the next create fails (a roll's)
	faultSyncDir                         // the next directory sync fails (a roll's)
	faultQuota                           // the disk fills up a few bytes on
	writeFaults
)

func (r *modelRun) drawWriteFault() writeFault {
	return writeFault(rapid.IntRange(int(faultWrite), int(writeFaults)-1).Draw(r.t, "write fault"))
}

// armWriteFault arms f and returns the operations it armed.
func (r *modelRun) armWriteFault(f writeFault) []simfs.Op {
	switch f {
	case faultWrite:
		r.fsys.FailNth(simfs.OpWrite, 1, nil)
		return []simfs.Op{simfs.OpWrite}
	case faultShortWrite, faultShortWriteNoTruncate:
		// Below the smallest frame (header plus a 2-byte key), so the
		// bytes that land are always a torn frame.
		r.fsys.FailNthPartial(simfs.OpWrite, 1, nil, rapid.IntRange(1, 20).Draw(r.t, "short write"))
		if f == faultShortWrite {
			return []simfs.Op{simfs.OpWrite}
		}
		r.fsys.FailNth(simfs.OpTruncate, 1, nil)
		return []simfs.Op{simfs.OpWrite, simfs.OpTruncate}
	case faultSync:
		r.fsys.FailNth(simfs.OpSync, 1, nil)
		return []simfs.Op{simfs.OpSync}
	case faultCreate:
		r.fsys.FailNth(simfs.OpCreate, 1, nil)
		return []simfs.Op{simfs.OpCreate}
	case faultSyncDir:
		r.fsys.FailNth(simfs.OpSyncDir, 1, nil)
		return []simfs.Op{simfs.OpSyncDir}
	case faultQuota:
		r.fsys.SetQuota(usedBytes(r.tb, r.fsys) + rapid.Int64Range(0, 200).Draw(r.t, "quota slack"))
	}
	return nil
}

// drawWrite draws a Put or a Delete of one of the model's keys.
func (r *modelRun) drawWrite() (key string, value []byte, del bool) {
	key, del = r.drawKey(), rapid.Bool().Draw(r.t, "delete")
	if !del {
		value = r.drawValue()
	}
	return key, value, del
}

func (r *modelRun) doWrite(key string, value []byte, del bool) error {
	if del {
		return r.e.Delete([]byte(key))
	}
	return r.e.Put([]byte(key), value)
}

// ack records an acknowledged write; under SyncAlways it is durable
// before it is acknowledged (DD 2.3.1.4).
func (r *modelRun) ack(next map[string][]byte) {
	r.m.ack(next)
	if r.e.opts.Sync == SyncAlways {
		r.m.markDurable()
	}
}

// write runs a Put or a Delete with fault f armed. A refused write and a
// write that fails while the engine stays writable change nothing; a write
// that fails and leaves the engine read-only has an unknown outcome
// (DD 2.3.3.1), so the next recovery may or may not show it.
func (r *modelRun) write(f writeFault) {
	key, value, del := r.drawWrite()
	want := r.refusal(key, value, del)
	armed := r.armWriteFault(f)
	before, upTo := activeID(r.tb, r.e), r.m.last()
	err := r.doWrite(key, value, del)
	fired := r.disarmFired(armed)
	if want != nil {
		requireOnlyEngineError(r.tb, err, want)
		for op, ok := range fired {
			require.False(r.t, ok, "a refused write reached %s", op)
		}
		return
	}
	r.noteRoll(before, upTo)
	next := r.m.next(key, value, del)
	if err == nil {
		r.ack(next)
		return
	}
	require.NotEqual(r.t, noFault, f, "a write without a fault failed: %v", err)
	readOnly := r.e.Stats().ReadOnly
	switch {
	case f == faultWrite || f == faultShortWrite || f == faultQuota:
		require.False(r.t, readOnly, "a failed append is truncated away and the engine stays writable (DD 2.3.1.7): %v", err)
	case f == faultSync && fired[simfs.OpSync]:
		require.True(r.t, readOnly, "a failed fsync makes the engine read-only (DD 2.7.3)")
	case f == faultShortWriteNoTruncate && fired[simfs.OpTruncate]:
		require.True(r.t, readOnly, "a failed truncate makes the engine read-only (DD 2.3.1.7)")
	}
	switch {
	case readOnly:
		requireOnlyEngineError(r.tb, err, ErrReadOnly)
		r.m.pending = next
		r.m.readOnly = true
	case f == faultQuota:
		requireOnlyEngineError(r.tb, err, ErrNoSpace)
	default:
		// The cause is simfs.ErrInjected, or io.ErrShortWrite for a short
		// write: the catch-all ErrIO of DD 2.3.3.4.
		requireOnlyEngineError(r.tb, err, ErrIO)
	}
}

// tear arms a torn write a few bytes on, then runs a write or a merge; the
// run ends in a crash either way (a crash right after the operation if the
// tear was past its last byte).
func (r *modelRun) tear() {
	r.fsys.TearAt(r.fsys.BytesWritten() + rapid.Int64Range(0, 64).Draw(r.t, "tear offset"))
	before, upTo := activeID(r.tb, r.e), r.m.last()
	if rapid.Bool().Draw(r.t, "tear a merge") {
		_, err := r.runCompact(rapid.Bool().Draw(r.t, "tear a step"))
		r.noteRoll(before, upTo)
		if !r.fsys.Crashed() {
			r.requireMergeOK(err)
			r.fsys.Crash()
		}
		return
	}
	key, value, del := r.drawWrite()
	want := r.refusal(key, value, del)
	err := r.doWrite(key, value, del)
	r.noteRoll(before, upTo)
	switch {
	case want != nil:
		requireOnlyEngineError(r.tb, err, want)
	case err == nil:
		r.ack(r.m.next(key, value, del))
	default:
		require.True(r.t, r.fsys.Crashed(), "a write failed without a tear: %v", err)
		r.m.pending = r.m.next(key, value, del)
	}
	if !r.fsys.Crashed() {
		r.fsys.Crash()
	}
}

// crashCompaction crashes a merge at a drawn point (DD 3.3 scenario 2),
// or right after it if the point is never reached.
func (r *modelRun) crashCompaction() {
	armDrawnCrash(r.t, r.fsys)
	before, upTo := activeID(r.tb, r.e), r.m.last()
	_, err := r.runCompact(rapid.Bool().Draw(r.t, "crash a step"))
	r.noteRoll(before, upTo)
	if !r.fsys.Crashed() {
		r.requireMergeOK(err)
		r.fsys.Crash()
	}
}

// requireMergeOK checks a merge that met no fault: refused on a read-only
// engine, otherwise successful.
func (r *modelRun) requireMergeOK(err error) {
	if r.m.readOnly {
		requireOnlyEngineError(r.tb, err, ErrReadOnly)
		return
	}
	require.NoError(r.t, err)
}
