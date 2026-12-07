package engine

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"math/rand/v2"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs"
)

// Engine benchmarks for DD 4.1 and DD 4.3 (ARCHITECTURE §13), on OSFS with
// the DD's reference shape: 16-byte keys, 256-byte values, 50 clients and
// sync=interval unless a benchmark says otherwise. They only report numbers
// (BENCHMARKS.md); nothing here asserts on timing (DD 4.1). This file has
// the load benchmarks; bench_disk_test.go has startup and the merge itself.
//
//	make bench
//	go test -run '^$' -bench '^BenchmarkMixed$' ./internal/engine/
//	go test -run '^$' -bench '^BenchmarkOpen$' -benchtime 3x ./internal/engine/ -args -bench-keys 100000

var (
	benchMBFlag   = flag.Int("bench-mb", 200, "MiB of data for the compaction benchmarks (DD 4.1: about 200 MB)")
	benchKeysFlag = flag.Int("bench-keys", 1_000_000, "keys for BenchmarkOpen and its memory measurement (DD 4.1, DD 4.3)")
)

const (
	benchKeySize   = 16
	benchValueSize = 256
	benchClients   = 50
	// benchKeyspace is how many keys Get, Put and Mixed spread over.
	benchKeyspace = 100_000
	// benchRecordSize is one frame: header, key and value.
	benchRecordSize = storage.HeaderSize + benchKeySize + benchValueSize
)

// benchKey writes the 16-byte key of i into dst.
func benchKey(dst []byte, i int) []byte { return fmt.Appendf(dst[:0], "k%015d", i) }

// benchValue is a 256-byte value. The engine never retains it, so all
// clients share one.
func benchValue() []byte {
	v := make([]byte, benchValueSize)
	for i := range v {
		v[i] = byte('a' + i%26)
	}
	return v
}

// benchOptions are the defaults: sync=interval with the real 1 s ticker,
// and the automatic compaction trigger off (the DD 4.1 baseline).
func benchOptions() Options { return Options{} }

// openBench opens an engine on dir and closes it when b ends.
func openBench(b *testing.B, fsys vfs.FS, dir string, opts Options) *Engine {
	b.Helper()
	e, err := Open(fsys, dir, opts)
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, e.Close()) })
	return e
}

// fillBench puts keys 0..n-1 once each, in order.
func fillBench(b *testing.B, e *Engine, n int) {
	b.Helper()
	key := make([]byte, 0, benchKeySize)
	value := benchValue()
	for i := range n {
		key = benchKey(key, i)
		require.NoError(b, e.Put(key, value))
	}
}

// benchClient is one load goroutine's state.
type benchClient struct {
	rng *rand.Rand
	key []byte
}

// randomKey returns one of keys 0..n-1, in a buffer reused by the next call.
func (c *benchClient) randomKey(n int) []byte {
	c.key = benchKey(c.key, c.rng.IntN(n))
	return c.key
}

// benchOp is one client operation.
type benchOp func(c *benchClient) error

// latencies gathers per-operation times from many goroutines.
type latencies struct {
	// mu guards all.
	mu  sync.Mutex
	all []time.Duration
}

func (l *latencies) add(d []time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all = append(l.all, d...)
}

// p99 is the nearest-rank 99th percentile, 0 with no samples.
func (l *latencies) p99() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.all) == 0 {
		return 0
	}
	s := slices.Clone(l.all)
	slices.Sort(s)
	rank := int(math.Ceil(0.99 * float64(len(s))))
	return s[max(rank, 1)-1]
}

// clientRNG is a client's own source, derived from -seed and its number.
func clientRNG(n uint64) *rand.Rand { return rand.New(rand.NewPCG(*seedFlag, n)) }

// runClients runs op b.N times from about benchClients goroutines
// (b.RunParallel) and reports P99 latency and throughput.
func runClients(b *testing.B, op benchOp) {
	b.Helper()
	b.ReportAllocs()
	procs := runtime.GOMAXPROCS(0)
	par := max(1, (benchClients+procs-1)/procs)
	b.SetParallelism(par)
	var lat latencies
	var clients atomic.Uint64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		c := &benchClient{rng: clientRNG(clients.Add(1)), key: make([]byte, 0, benchKeySize)}
		local := make([]time.Duration, 0, 1024)
		for pb.Next() {
			start := time.Now()
			if err := op(c); err != nil {
				b.Error(err)
				return
			}
			local = append(local, time.Since(start))
		}
		lat.add(local)
	})
	b.StopTimer()
	b.ReportMetric(float64(lat.p99().Nanoseconds()), "p99-ns/op")
	if s := b.Elapsed().Seconds(); s > 0 {
		b.ReportMetric(float64(b.N)/s, "ops/s")
	}
	b.ReportMetric(float64(par*procs), "clients")
}

// ignoreMissing treats ErrKeyNotFound as success: under a mixed load a
// key may have been deleted by another client.
func ignoreMissing(err error) error {
	if errors.Is(err, ErrKeyNotFound) {
		return nil
	}
	return err
}

func benchGetOp(e *Engine, keys int) benchOp {
	return func(c *benchClient) error {
		_, err := e.Get(c.randomKey(keys))
		return err
	}
}

func benchPutOp(e *Engine, keys int) benchOp {
	value := benchValue()
	return func(c *benchClient) error { return e.Put(c.randomKey(keys), value) }
}

// benchMixedOp is the DD 4.1 mixed profile: 80% GET, 15% PUT, 5% DELETE.
func benchMixedOp(e *Engine, keys int) benchOp {
	value := benchValue()
	return func(c *benchClient) error {
		key := c.randomKey(keys)
		var err error
		switch r := c.rng.IntN(100); {
		case r < 80:
			_, err = e.Get(key)
		case r < 95:
			err = e.Put(key, value)
		default:
			err = e.Delete(key)
		}
		return ignoreMissing(err)
	}
}

// BenchmarkGet: DD 4.1 "GET Only" (targets: P99 ≤ 1 ms, ≥ 20,000 ops/s).
func BenchmarkGet(b *testing.B) {
	e := openBench(b, vfs.OSFS{}, b.TempDir(), benchOptions())
	fillBench(b, e, benchKeyspace)
	runClients(b, benchGetOp(e, benchKeyspace))
}

// BenchmarkPut: DD 4.1 "PUT Only" (targets: P99 ≤ 4 ms, ≥ 12,000 ops/s).
func BenchmarkPut(b *testing.B) {
	e := openBench(b, vfs.OSFS{}, b.TempDir(), benchOptions())
	runClients(b, benchPutOp(e, benchKeyspace))
}

// BenchmarkMixed: DD 4.1 "Mixed Workload" (targets: P99 ≤ 3 ms,
// ≥ 15,000 ops/s).
func BenchmarkMixed(b *testing.B) {
	e := openBench(b, vfs.OSFS{}, b.TempDir(), benchOptions())
	fillBench(b, e, benchKeyspace)
	runClients(b, benchMixedOp(e, benchKeyspace))
}

// BenchmarkMixedDuringCompaction: DD 4.1 "Mixed Workload під час активного
// Compaction" (targets: P99 ≤ 5 ms, ≥ 10,000 ops/s, at most 35–40% below
// the baseline). One data set of -bench-mb MiB, half of it garbage, serves
// both runs: compaction=off is the baseline, and compaction=on runs full
// merges back to back for the whole run. Each merge rewrites every live
// record, so the merge load stays the same after the garbage is gone.
func BenchmarkMixedDuringCompaction(b *testing.B) {
	e := openBench(b, vfs.OSFS{}, b.TempDir(), benchOptions())
	keys := *benchMBFlag << 20 / (2 * benchRecordSize)
	fillBench(b, e, keys)
	fillBench(b, e, keys) // overwrites every key: half the data is garbage
	st := e.Stats()
	b.Logf("data: %d keys, %d MiB on disk, garbage %.0f%%", st.Keys, st.DiskBytes>>20, 100*st.GarbageRatio)

	b.Run("compaction=off", func(b *testing.B) {
		runClients(b, benchMixedOp(e, keys))
	})
	b.Run("compaction=on", func(b *testing.B) {
		stop := compactLoop(b, e)
		runClients(b, benchMixedOp(e, keys))
		b.ReportMetric(float64(stop()), "merges-started")
	})
}

// compactLoop runs full merges back to back until stop is called. stop
// cancels the running merge, waits for the goroutine and returns how many
// merges started: a merge of the whole data set can outlast a short run,
// so a merge was running whenever the count is at least 1.
func compactLoop(b *testing.B, e *Engine) (stop func() int) {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	merges := 0
	wg.Go(func() {
		for ctx.Err() == nil {
			merges++
			if err := e.Compact(ctx); err != nil {
				if ctx.Err() == nil { // not canceled by stop
					b.Error(err)
				}
				return
			}
		}
	})
	return func() int {
		cancel()
		wg.Wait()
		return merges
	}
}

// BenchmarkPutAlways: DD 4.1 "Групова фіксація": PUT under sync=always with
// 50 clients, with group commit and with one fsync per write. group=false
// lets one Put into the engine at a time, so every commit batch holds one
// request and pays its own fsync; fsyncs/op shows the difference.
func BenchmarkPutAlways(b *testing.B) {
	for _, group := range []bool{true, false} {
		b.Run(fmt.Sprintf("group=%t", group), func(b *testing.B) {
			m := newMeterFS()
			e := openBench(b, m, b.TempDir(), Options{Sync: SyncAlways})
			op := benchPutOp(e, benchKeyspace)
			if !group {
				var one sync.Mutex
				shared := op
				op = func(c *benchClient) error {
					one.Lock()
					defer one.Unlock()
					return shared(c)
				}
			}
			before := m.syncs.Load()
			runClients(b, op)
			b.ReportMetric(float64(m.syncs.Load()-before)/float64(b.N), "fsyncs/op")
		})
	}
}
