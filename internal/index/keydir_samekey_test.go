package index

import (
	"math/rand/v2"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// keyEvent is one Put or Delete as its caller saw it: the state KeyDir held
// just before (from) and the state it left (to). A state is an entry or
// absent.
type keyEvent struct {
	from, to     CommandIndex
	fromOK, toOK bool // false: absent
}

// TestKeyDir_SameKeyWritersMatchModel (DD 3.2, ARCHITECTURE §13): writers
// share every key. Each Put writes an entry no other call writes, so the
// previous entry each call gets back names the call it followed. The model:
// all calls on a key form one sequence, starting from absent and ending at
// the final state. In that sequence every entry is handed on exactly once,
// except the final one, and absent is handed on once more than it is
// produced, minus one if the key ends absent.
func TestKeyDir_SameKeyWritersMatchModel(t *testing.T) {
	const writers, numKeys, opsPerWriter = 8, 16, 4000
	rng := newRand(t)
	seeds := make([]uint64, writers)
	for w := range seeds {
		seeds[w] = rng.Uint64()
	}
	keys := make([][]byte, numKeys)
	for i := range keys {
		keys[i] = []byte("shared:" + strconv.Itoa(i))
	}

	kd := New()
	events := make([][]keyEvent, writers) // per writer, merged after
	var wg sync.WaitGroup
	start := make(chan struct{})
	for w := range writers {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(seeds[w], uint64(w)))
			<-start
			for i := range opsPerWriter {
				k := r.IntN(numKeys)
				var ev keyEvent
				if r.IntN(4) == 0 {
					ev.from, ev.fromOK = kd.Delete(keys[k])
				} else {
					// Unique per call: FileID names the writer, the offset the call.
					ev.to, ev.toOK = CommandIndex{FileID: uint32(w), ValueSize: uint32(k), ValueOffset: int64(i)}, true
					ev.from, ev.fromOK = kd.Put(keys[k], ev.to)
				}
				if ev.fromOK {
					assert.Equal(t, uint32(k), ev.from.ValueSize, "entry of another key came back")
				}
				events[w] = append(events[w], ev)
			}
		})
	}
	close(start)
	wg.Wait()

	byKey := make([][]keyEvent, numKeys)
	for _, evs := range events {
		for _, ev := range evs {
			k := ev.to.ValueSize
			if !ev.toOK {
				k = ev.from.ValueSize // a Delete: from names the key, or nothing was there
			}
			if !ev.toOK && !ev.fromOK {
				continue // a Delete of an absent key hands absent to itself
			}
			byKey[k] = append(byKey[k], ev)
		}
	}
	live := 0
	for k := range numKeys {
		final, finalOK := kd.Get(keys[k])
		if finalOK {
			live++
		}
		checkKeySequence(t, k, byKey[k], final, finalOK)
	}
	assert.Equal(t, live, kd.Len())
}

// checkKeySequence checks the conservation rule of the model for one key.
func checkKeySequence(tb testing.TB, k int, evs []keyEvent, final CommandIndex, finalOK bool) {
	tb.Helper()
	handedOn := make(map[CommandIndex]int)
	produced := make(map[CommandIndex]bool)
	absentFrom, absentTo := 0, 0
	for _, ev := range evs {
		if ev.fromOK {
			handedOn[ev.from]++
		} else {
			absentFrom++
		}
		if ev.toOK {
			require.False(tb, produced[ev.to], "key %d: entry %+v written twice", k, ev.to)
			produced[ev.to] = true
		} else {
			absentTo++
		}
	}
	if finalOK {
		assert.True(tb, produced[final], "key %d: final entry %+v was never written", k, final)
	}
	for entry := range produced {
		want := 1
		if finalOK && entry == final {
			want = 0
		}
		assert.Equal(tb, want, handedOn[entry], "key %d: entry %+v (writer %d, call %d)",
			k, entry, entry.FileID, entry.ValueOffset)
	}
	for entry := range handedOn {
		assert.True(tb, produced[entry], "key %d: handed on %+v that nobody wrote", k, entry)
	}
	wantAbsentFrom := 1 + absentTo
	if !finalOK {
		wantAbsentFrom--
	}
	assert.Equal(tb, wantAbsentFrom, absentFrom, "key %d: absent handed on", k)
}
