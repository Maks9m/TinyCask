package engine

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// DD 3.4 properties 4 (one key, many writers) and 8 (group commit) with
// rapid. Writers' plans are drawn before they start, since rapid draws
// must come from the test goroutine; the writers then race for real.

// writerOp is one planned Put or Delete.
type writerOp struct {
	key   string
	value []byte
	del   bool
}

// drawPlans draws one plan per writer over the keys "<prefix>0".."<prefix>n-1"
// for writer w (prefix "%s" is filled with w, so keys may be shared or not).
// Values are unique per op and padded to a drawn length, so segments roll.
func drawPlans(t *rapid.T, writers int, keyName func(w, k int) string, keys int) [][]writerOp {
	plans := make([][]writerOp, writers)
	for w := range plans {
		n := rapid.IntRange(1, 30).Draw(t, "ops")
		for i := range n {
			op := writerOp{key: keyName(w, rapid.IntRange(0, keys-1).Draw(t, "key"))}
			if op.del = rapid.IntRange(0, 3).Draw(t, "kind") == 0; !op.del {
				pad := rapid.IntRange(0, 300).Draw(t, "padding")
				op.value = fmt.Appendf(nil, "w%d-op%d-%s", w, i, strings.Repeat("v", pad))
			}
			plans[w] = append(plans[w], op)
		}
	}
	return plans
}

// runWriters starts one goroutine per plan at the same instant and waits.
// do returns false to stop that writer early.
func runWriters(plans [][]writerOp, do func(w int, op writerOp) bool) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for w, plan := range plans {
		wg.Go(func() {
			<-start
			for _, op := range plan {
				if !do(w, op) {
					return
				}
			}
		})
	}
	close(start)
	wg.Wait()
}

func doWriterOp(e *Engine, op writerOp) error {
	if op.del {
		return e.Delete([]byte(op.key))
	}
	return e.Put([]byte(op.key), op.value)
}

// frameCounts counts the PUT and DELETE frames of every key over every data
// file in replay order (segments only: these tests never merge), and
// requires each tombstone to follow a PUT of its key (DD 2.3.1.3).
func frameCounts(t *rapid.T, tb testing.TB, fsys *simfs.SimFS) map[string][2]int {
	counts := make(map[string][2]int)
	last := make(map[string]storage.RecordType)
	for _, base := range dataFiles(tb, fsys, testDir) {
		data := readFile(tb, fsys, filepath.Join(testDir, base))
		for off := 0; off < len(data); {
			rec, ok := checkerDecode(data, off)
			require.True(t, ok, "%s offset %d", base, off)
			key := string(rec.key)
			c := counts[key]
			if rec.typ == storage.TypeDelete {
				require.Equal(t, storage.TypePut, last[key],
					"%s offset %d: a tombstone of %s that follows no PUT of it", base, off, key)
				c[1]++
			} else {
				c[0]++
			}
			counts[key], last[key] = c, rec.typ
			off += rec.size
		}
	}
	return counts
}

// readKeys returns the value of each key, "" for an absent one (values are
// never empty here).
func readKeys(t *rapid.T, e *Engine, keys []string) map[string]string {
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		v, err := e.Get([]byte(k))
		if errors.Is(err, ErrKeyNotFound) {
			out[k] = ""
			continue
		}
		require.NoError(t, err, k)
		out[k] = string(v)
	}
	return out
}

// TestProperty_SameKeyWriters is DD 3.4 property 4: goroutines started at
// once run random PUT/DELETE over a few shared keys under each sync policy.
// Every tombstone follows a PUT of its key (DD 2.3.1.3), the successful
// calls of each kind equal that kind's frames per key, KeyDir points at
// each key's last record (DD 2.3.1.5), and a restart keeps the state.
func TestProperty_SameKeyWriters(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		tb := rapidTB{TB: t, rt: rt}
		fsys := simfs.New()
		opts := propOptions(rt)
		// The writers' keys and values are drawn below for the default limits.
		opts.MaxKeySize, opts.MaxValueSize = DefaultMaxKeySize, DefaultMaxValueSize
		opts.Sync = SyncPolicy(rapid.IntRange(0, int(SyncNever)).Draw(rt, "sync"))
		e, err := Open(fsys, testDir, opts)
		require.NoError(rt, err)

		keyCount := rapid.IntRange(1, 4).Draw(rt, "keys")
		keyName := func(_, k int) string { return fmt.Sprintf("s%d", k) }
		plans := drawPlans(rt, rapid.IntRange(2, 8).Draw(rt, "writers"), keyName, keyCount)
		var mu sync.Mutex
		calls := make(map[string][2]int) // successful Puts and Deletes per key
		runWriters(plans, func(_ int, op writerOp) bool {
			err := doWriterOp(e, op)
			if op.del && errors.Is(err, ErrKeyNotFound) {
				return true // a missing key writes nothing
			}
			if !assert.NoError(tb, err, op.key) {
				return false
			}
			mu.Lock()
			defer mu.Unlock()
			c := calls[op.key]
			if op.del {
				c[1]++
			} else {
				c[0]++
			}
			calls[op.key] = c
			return true
		})
		require.False(rt, rt.Failed())

		require.Equal(rt, calls, frameCounts(rt, tb, fsys), "successful calls per kind = frames per kind, per key")
		checkInvariants(tb, fsys, testDir, e) // KeyDir points at each key's last record
		keys := make([]string, keyCount)
		for k := range keys {
			keys[k] = keyName(0, k)
		}
		before := readKeys(rt, e, keys)
		require.NoError(rt, e.Close())
		e = reopenOnce(tb, fsys, opts)
		require.Equal(rt, before, readKeys(rt, e, keys), "a restart keeps the state")
		require.NoError(rt, e.Close())
	})
}

// gcWriter is what property 8 knows of one writer: the last acknowledged
// state of each of its keys, and the op that failed (unknown outcome).
type gcWriter struct {
	acked    map[string]string // "" = absent
	inFlight *writerOp
}

// TestProperty_GroupCommitSurvivesPowerLoss is DD 3.4 property 8: under
// SyncAlways with many writers, a power loss at a drawn point (the nth
// write or fsync, or a torn write) loses no acknowledged write (DD 2.7.1);
// only the op each writer had in flight may or may not apply. Up to the
// crash, no batch fsyncs twice and no fsync comes without a write before
// it, so the fsyncs number at most the batches (DD 2.3.1.4). Each writer
// owns its keys, so its acknowledgments order them.
func TestProperty_GroupCommitSurvivesPowerLoss(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		tb := rapidTB{TB: t, rt: rt}
		fsys := simfs.New()
		opts := commitOptions(SyncAlways) // segments too big to roll: every fsync is a batch's
		e, err := Open(fsys, testDir, opts)
		require.NoError(rt, err)

		writers := rapid.IntRange(2, 8).Draw(rt, "writers")
		keyName := func(w, k int) string { return fmt.Sprintf("w%d-k%d", w, k) }
		plans := drawPlans(rt, writers, keyName, 3)
		state := make([]gcWriter, writers)
		for w := range state {
			state[w].acked = make(map[string]string)
		}
		mark := len(fsys.Log())
		armPowerLossPoint(rt, fsys)
		runWriters(plans, func(w int, op writerOp) bool {
			err := doWriterOp(e, op)
			switch {
			case err == nil:
				state[w].acked[op.key] = string(op.value)
			case op.del && errors.Is(err, ErrKeyNotFound):
			default:
				state[w].inFlight = &op
				return false
			}
			return true
		})
		requireFsyncPerBatch(rt, fsys.Log()[mark:])

		if !fsys.Crashed() {
			fsys.Crash()
		}
		require.Error(rt, e.Close())
		if rapid.Bool().Draw(rt, "keep a prefix") {
			seed := rapid.Uint64().Draw(rt, "prefix seed")
			fsys.Restart(simfs.KeepUnsyncedPrefix(rand.New(rand.NewPCG(seed, seed))))
		} else {
			fsys.Restart(simfs.LoseUnsynced)
		}
		e = reopenOnce(tb, fsys, opts)
		for w, s := range state {
			for k := range 3 {
				key := keyName(w, k)
				got := readKeys(rt, e, []string{key})[key]
				ok := got == s.acked[key]
				if f := s.inFlight; f != nil && f.key == key {
					ok = ok || got == string(f.value)
				}
				require.True(rt, ok, "%s: got %q, acknowledged %q, in flight %+v", key, got, s.acked[key], s.inFlight)
			}
		}
		require.NoError(rt, e.Close())
	})
}

// armPowerLossPoint arms a crash at the nth write or fsync, or a torn
// write a drawn number of bytes on. A point never reached never fires.
func armPowerLossPoint(t *rapid.T, fsys *simfs.SimFS) {
	if rapid.IntRange(0, 2).Draw(t, "crash kind") == 0 {
		fsys.TearAt(fsys.BytesWritten() + rapid.Int64Range(0, 4000).Draw(t, "tear offset"))
		return
	}
	op := rapid.SampledFrom([]simfs.Op{simfs.OpWrite, simfs.OpSync}).Draw(t, "crash op")
	n := rapid.IntRange(1, 60).Draw(t, "crash call")
	calls := 0
	var hook func(string)
	hook = func(string) {
		if calls++; calls < n {
			fsys.OnNext(op, hook)
			return
		}
		fsys.Crash()
	}
	fsys.OnNext(op, hook)
}

// requireFsyncPerBatch checks the data-file writes and fsyncs in log: an
// fsync always follows at least one write since the previous fsync, so no
// batch fsyncs twice or without a frame, and fsyncs ≤ batches.
func requireFsyncPerBatch(t *rapid.T, log []string) {
	wrote := false
	for i, entry := range log {
		word, base, _ := strings.Cut(entry, " ")
		if _, ok, err := storage.ParseFileName(base); err != nil || !ok {
			continue
		}
		switch word {
		case "write":
			wrote = true
		case "sync":
			require.True(t, wrote, "log entry %d: an fsync with no write since the last one: %v", i, log)
			wrote = false
		}
	}
}
