package engine

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// TestCounters_MatchDiskAfterRandomHistory (DD 2.5, "Лічильники файлів"):
// the file counters change wherever KeyDir does (commit path, swap, replay),
// so on a running engine, after any history of puts, overwrites, deletes and
// full merges, they equal a recount from the files on disk; and they still
// do after a reopen rebuilds them from scans and hints. Re-run a failure
// with -seed.
func TestCounters_MatchDiskAfterRandomHistory(t *testing.T) {
	rng := testRand(t)
	for round := range 8 {
		t.Run(fmt.Sprintf("round-%d", round), func(t *testing.T) {
			sim := simfs.New()
			opts := testOptions(limits{})
			e := openTest(t, sim, opts)
			h := newHistory()
			for step := range 300 {
				key := numKey(rng.IntN(24))
				switch r := rng.IntN(100); {
				case r < 60:
					h.put(t, e, key, strings.Repeat(string(rune('a'+step%26)), rng.IntN(200)))
				case r < 85:
					if _, live := h.live[key]; live {
						h.del(t, e, key)
					}
				case r < 90:
					require.NoError(t, e.Compact(context.Background()))
				}
				if step%50 == 49 {
					checkCounters(t, sim, testDir, e)
				}
			}
			checkCounters(t, sim, testDir, e)
			checkLiveSum(t, e)
			require.NoError(t, e.Close())
			e = reopen(t, sim, sim, testDir, opts) // runs checkCounters
			h.check(t, e)
		})
	}
}

// TestCounters_WriteDuringCompaction (DD 2.5.5, DD 2.5.8): a Put or Delete between
// the copy and the swap, and one between the swap and the end of the merge,
// leave the counters equal to a recount from disk once the merge ends.
func TestCounters_WriteDuringCompaction(t *testing.T) {
	cases := []struct {
		name string
		hook func(o *Options, f func())
	}{
		{"after copy", func(o *Options, f func()) { o.hooks.afterCopy = f }},
		{"after swap", func(o *Options, f func()) { o.hooks.afterSwap = f }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sim := simfs.New()
			opts := testOptions(limits{})
			var once sync.Once
			var e *Engine
			tc.hook(&opts, func() {
				once.Do(func() {
					require.NoError(t, e.Put([]byte(numKey(1)), []byte("during")))
					require.NoError(t, e.Delete([]byte(numKey(2))))
				})
			})
			e = openTest(t, sim, opts)
			h := newHistory()
			for i := range 20 {
				h.put(t, e, numKey(i), strings.Repeat("v", 100))
			}
			require.NoError(t, e.Compact(context.Background()))
			h.live[numKey(1)] = "during"
			delete(h.live, numKey(2))
			h.gone[numKey(2)] = true
			h.check(t, e)
			checkCounters(t, sim, testDir, e)
			checkLiveSum(t, e)
		})
	}
}

// checkLiveSum: the sum of Live over all files is liveBytes (DD 2.5).
func checkLiveSum(tb testing.TB, e *Engine) {
	tb.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	var sum int64
	for _, c := range e.files {
		sum += c.Live
	}
	assert.Equal(tb, e.liveBytes.Load(), sum, "sum of Live over all files")
}
