package engine

import (
	"context"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/vfs"
)

// Benchmarks of startup and of the merge itself (DD 4.1, DD 4.3). Both
// build large data sets; run them with a fixed -benchtime such as 3x, as
// `make bench` does.

// mergeLoadClients is how many goroutines keep up a light load while
// BenchmarkCompactStepVsFull merges, so it can report P99 during it.
const mergeLoadClients = 4

// BenchmarkOpen: DD 4.1 "Hint-файли": Open of -bench-keys keys after a
// merge, from the hint file and by a full scan; DD 4.1 "Hint-файли
// сегментів": the same keys in sealed segments, from segment hints and by
// a full scan (openSegments); and DD 4.3: the heap the
// opened engine holds (KeyDir and file counters), against the formula
// N × (key + 48 bytes).
func BenchmarkOpen(b *testing.B) {
	dir := b.TempDir()
	keys := *benchKeysFlag
	e := openBench(b, vfs.OSFS{}, dir, benchOptions())
	fillBench(b, e, keys)
	require.NoError(b, e.Compact(context.Background()))
	require.NoError(b, e.Close()) // releases LOCK; the cleanup's Close is a no-op
	require.Len(b, hintFiles(b, vfs.OSFS{}, dir), 1, "the merge wrote a hint")
	b.Logf("data: %d keys, %d MiB on disk", keys, totalFileSize(b, vfs.OSFS{}, dir)>>20)

	for _, c := range []struct {
		name   string
		ignore bool
	}{{"hints", false}, {"scan", true}} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			opts := benchOptions()
			opts.ignoreHints = c.ignore
			for b.Loop() {
				openAndCheck(b, dir, opts, keys)
			}
		})
	}

	openSegments(b, keys)

	b.Run("memory", func(b *testing.B) {
		var held uint64
		for b.Loop() {
			before := liveHeap()
			e2, err := Open(vfs.OSFS{}, dir, benchOptions())
			require.NoError(b, err)
			after := liveHeap()
			n := e2.Stats().Keys
			require.NoError(b, e2.Close())
			require.Equal(b, keys, n)
			held = after - min(before, after)
		}
		b.ReportMetric(float64(held)/(1<<20), "heap-MiB")
		b.ReportMetric(float64(held)/float64(keys), "heap-B/key")
		b.ReportMetric(float64(keys*(benchKeySize+48))/(1<<20), "formula-MiB")
	})
}

// openSegments is DD 4.1 "Hint-файли сегментів": Open of keys keys held in
// sealed segments with no merge, from the segment hints (DD 2.2.3) and by
// a full scan. The hints are written by the engine that wrote the data,
// so the segment that was active then has none and stays last in replay
// order: each Open reads it in full, as a restart after writing would.
// Each Open of the loop adds one empty active segment and queues none of
// it for a hint (manualSegmentHints), so the directory barely changes.
func openSegments(b *testing.B, keys int) {
	b.Helper()
	dir := b.TempDir()
	opts := benchOptions()
	opts.manualSegmentHints = true
	e, err := Open(vfs.OSFS{}, dir, opts)
	require.NoError(b, err)
	fillBench(b, e, keys)
	e.writeSegmentHints(context.Background())
	require.NoError(b, e.Close())
	hints := segmentHintFiles(b, vfs.OSFS{}, dir)
	require.Len(b, hints, len(dataFiles(b, vfs.OSFS{}, dir))-1, "every sealed segment has a hint")
	b.Logf("segments: %d keys, %d MiB in %d segments, %d hints",
		keys, totalFileSize(b, vfs.OSFS{}, dir)>>20, len(hints)+1, len(hints))

	for _, c := range []struct {
		name   string
		ignore bool
	}{{"segment-hints", false}, {"segment-scan", true}} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			o := opts
			o.ignoreHints = c.ignore
			for b.Loop() {
				openAndCheck(b, dir, o, keys)
			}
		})
	}
}

// openAndCheck opens dir, checks that every key is back and closes it.
func openAndCheck(b *testing.B, dir string, opts Options, keys int) {
	b.Helper()
	e, err := Open(vfs.OSFS{}, dir, opts)
	require.NoError(b, err)
	n := e.Stats().Keys
	require.NoError(b, e.Close())
	require.Equal(b, keys, n)
}

// liveHeap is the heap in use by live objects, after a full collection.
func liveHeap() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// BenchmarkCompactStepVsFull: DD 4.1 "Інкрементальне злиття": on the same
// data (-bench-mb MiB, about half of it garbage, unevenly spread), steps
// until none is admissible against one full merge. It reports bytes
// written per byte reclaimed, the peak extra disk and heap, and P99 of GET
// and PUT from a light load during the merge. Each iteration builds the
// data afresh; the metrics are the last iteration's (ns/op is the mean).
func BenchmarkCompactStepVsFull(b *testing.B) {
	for _, mode := range []string{"step", "full"} {
		b.Run("mode="+mode, func(b *testing.B) {
			var res mergeResult
			for range b.N {
				b.StopTimer()
				m := newMeterFS()
				e, keys := buildSkewed(b, m)
				b.StartTimer()
				res = measureMerge(b, e, m, keys, mode == "step")
				b.StopTimer()
				require.NoError(b, e.Close())
			}
			res.report(b)
		})
	}
}

// buildSkewed writes about -bench-mb MiB with garbage spread unevenly: one
// pass over every key, then as many updates again, 80% of them to the
// first tenth of the keys. The old files keep most of the cold keys and
// end up about a quarter garbage; the newer ones are mostly superseded
// updates of hot keys. Segments are a sixteenth of the data and a step's
// window at most a quarter, so steps must choose (DD 2.5.8).
func buildSkewed(b *testing.B, m *meterFS) (*Engine, int) {
	b.Helper()
	total := int64(*benchMBFlag) << 20
	keys := int(total / (2 * benchRecordSize))
	opts := benchOptions()
	opts.MaxSegmentSize = max(total/16, 64<<10)
	opts.CompactMaxBytes = max(total/4, 2*opts.MaxSegmentSize)
	// The caller closes it after each run; Close again is a no-op.
	e := openBench(b, m, filepath.Join(b.TempDir(), "data"), opts)
	fillBench(b, e, keys)

	rng := clientRNG(0)
	key := make([]byte, 0, benchKeySize)
	value := benchValue()
	hot := max(keys/10, 1)
	for range keys {
		i := rng.IntN(keys)
		if rng.IntN(100) < 80 {
			i = rng.IntN(hot)
		}
		key = benchKey(key, i)
		require.NoError(b, e.Put(key, value))
	}
	st := e.Stats()
	b.Logf("data: %d keys, %d files, %d MiB on disk, garbage %.0f%%",
		st.Keys, st.DataFiles, st.DiskBytes>>20, 100*st.GarbageRatio)
	return e, keys
}

// mergeResult is what one measured merge reports.
type mergeResult struct {
	merges                 int
	written, removed, peak int64
	peakHeap               uint64
	getP99, putP99         time.Duration
}

func (r mergeResult) report(b *testing.B) {
	reclaimed := r.removed - r.written
	if reclaimed > 0 {
		b.ReportMetric(float64(r.written)/float64(reclaimed), "written/reclaimed")
	}
	b.ReportMetric(float64(reclaimed)/(1<<20), "reclaimed-MiB")
	b.ReportMetric(float64(r.written)/(1<<20), "written-MiB")
	b.ReportMetric(float64(r.peak)/(1<<20), "peak-disk-MiB")
	b.ReportMetric(float64(r.peakHeap)/(1<<20), "peak-heap-MiB")
	b.ReportMetric(float64(r.merges), "merges")
	b.ReportMetric(float64(r.getP99.Nanoseconds()), "get-p99-ns")
	b.ReportMetric(float64(r.putP99.Nanoseconds()), "put-p99-ns")
}

// measureMerge runs the merge (steps until none is admissible, or one full
// merge) under a light load and a heap sampler, both stopped before it
// returns.
func measureMerge(b *testing.B, e *Engine, m *meterFS, keys int, steps bool) mergeResult {
	b.Helper()
	baseHeap := liveHeap()
	m.resetMerge()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	// Also on a failed require below, which exits through runtime.Goexit.
	stop := func() {
		cancel()
		wg.Wait()
	}
	defer stop()
	var gets, puts latencies
	for n := range mergeLoadClients {
		wg.Go(func() { mergeLoad(ctx, b, e, keys, uint64(n+1), &gets, &puts) })
	}
	var peakHeap atomic.Uint64
	wg.Go(func() { sampleHeap(ctx, &peakHeap) })

	var res mergeResult
	if steps {
		for {
			ran, err := e.CompactStep(context.Background())
			if err != nil || !ran {
				require.NoError(b, err)
				break
			}
			res.merges++
		}
	} else {
		res.merges = 1
		require.NoError(b, e.Compact(context.Background()))
	}
	stop() // a second call from the defer finds nothing left to wait for

	res.written, res.removed, res.peak = m.mergeCounts()
	res.peakHeap = peakHeap.Load() - min(baseHeap, peakHeap.Load())
	res.getP99, res.putP99 = gets.p99(), puts.p99()
	return res
}

// mergeLoad is one load client during a measured merge: 90% GET, 10% PUT
// over every key, until ctx ends.
func mergeLoad(ctx context.Context, b *testing.B, e *Engine, keys int, n uint64, gets, puts *latencies) {
	c := &benchClient{rng: clientRNG(n), key: make([]byte, 0, benchKeySize)}
	value := benchValue()
	var g, p []time.Duration
	for ctx.Err() == nil {
		key := c.randomKey(keys)
		start := time.Now()
		if c.rng.IntN(10) == 0 {
			if err := e.Put(key, value); err != nil {
				b.Error(err)
				break
			}
			p = append(p, time.Since(start))
			continue
		}
		if _, err := e.Get(key); err != nil {
			b.Error(err)
			break
		}
		g = append(g, time.Since(start))
	}
	gets.add(g)
	puts.add(p)
}

// heapMetric is the runtime/metrics name of the bytes held by heap
// objects, live or not yet swept. Reading it does not stop the world.
const heapMetric = "/memory/classes/heap/objects:bytes"

// sampleHeap records the largest heap reading, every millisecond, until
// ctx ends.
func sampleHeap(ctx context.Context, peak *atomic.Uint64) {
	sample := []metrics.Sample{{Name: heapMetric}}
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		metrics.Read(sample)
		if v := sample[0].Value.Uint64(); v > peak.Load() {
			peak.Store(v)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
