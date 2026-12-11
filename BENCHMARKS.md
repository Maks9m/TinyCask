# Benchmarks

Measurements for DD 4.1 (performance) and DD 4.3 (memory), recorded for group G9 on 2026-12-06. They are reported, not enforced: no test asserts on timing (DD 4.1), because timings on a laptop and in CI are not stable. Numbers vary between runs by tens of percent; the conclusions below hold with large margins.

## Setup

| | |
| --- | --- |
| Hardware | Apple M1 Pro (10 cores), 16 GiB RAM, internal Apple SSD |
| OS | macOS 27.2.1 (Darwin arm64) |
| Go | go1.27.4 |
| Client | redis-benchmark 8.10.3 (end to end) |
| Policy | `sync=interval` (1 s) unless stated; the automatic compaction trigger off (`CompactInterval 0`, `-compact-interval 0`), so only the merges the benchmark starts run |
| Shape | 16-byte keys, 256-byte values (a 293-byte record), 50 clients (DD 4.1 reference conditions) |
| Data | 100,000 keys for GET/PUT/mixed; about 200 MiB with half of it garbage for the compaction runs; 1,000,000 keys for startup and memory |

Commands:

```bash
make bench        # engine level: go test -bench on OSFS (internal/engine/bench_test.go, bench_disk_test.go)
make bench-e2e    # end to end: ./scripts/bench.sh, redis-benchmark against bin/tinycask over TCP
```

**Engine level.** Each load benchmark runs `b.RunParallel` with 50 goroutines (`SetParallelism(5)` × 10 cores) calling the engine directly, timing every operation, and reports `p99-ns/op` (nearest rank) and `ops/s` (b.N over elapsed time). Startup and the merge comparison build hundreds of MB per run, so `make bench` runs them a fixed 3 times (`BENCH_HEAVY_TIME`); `BENCH_ARGS='-bench-mb 20 -bench-keys 100000'` shrinks the data for a quick run.

**End to end.** `scripts/bench.sh` starts `bin/tinycask` on a fresh directory and runs `redis-benchmark -c 50 -n 500000 -d 256` with random keys `key:<12 digits>`. The mixed profile is three `redis-benchmark` processes at once: GET with 40 clients, SET with 8 and `DEL` with 2, with requests split 80/15/5. Its throughput is all requests over the wall time of the three processes, and its P99 is the worst of their three P99s. For the compaction scenarios the server restarts on a new directory, about 200 MiB of SETs are loaded (2 × 357,875 random SETs over 357,875 keys), then the mixed run is measured once as the baseline and once with `COMPACT` running back to back.

## Results against DD 4.1

| Scenario | DD target | Engine (P99, ops/s) | End to end (P99, ops/s) | Verdict |
| --- | --- | --- | --- | --- |
| GET only | P99 ≤ 1 ms, ≥ 20,000 ops/s | 0.029 ms, 851,700 | 0.51 ms, 98,386 | **met** |
| PUT only | P99 ≤ 4 ms, ≥ 12,000 ops/s | 1.39 ms, 231,106 | 2.97 ms, 63,914 | **met** |
| Mixed 80/15/5 | P99 ≤ 3 ms, ≥ 15,000 ops/s | 0.52 ms, 628,708 | 0.78 ms, 109,963 | **met** |
| Mixed during compaction | P99 ≤ 5 ms, ≥ 10,000 ops/s | 0.69 ms, 507,520 | 0.56 ms, 114,051 | **met** |
| Throughput drop under compaction | ≤ 35–40% below baseline | −28% (701k → 508k) | −1% (115k → 114k) | **met** |
| GET P99 during compaction | ≤ 5 ms | 0.69 ms (all ops) | 0.56 ms | **met** |

Every DD 4.1 target is met, so no miss needs explaining. Notes:

- **End to end is bound by the client and loopback TCP**, not the engine: about 100k ops/s whatever the workload, against 230k–850k at engine level. That is also why compaction barely shows end to end (−1%): the server has spare CPU while `redis-benchmark` saturates.
- **PUT P99** is the highest of the load numbers (1.39 ms at engine level, 2.97 ms end to end) because 50 writers queue behind one writer lock; group commit keeps the queue short. An earlier end-to-end run on the same machine gave 97,790 ops/s with P99 0.76 ms; the table shows the later, worse run.
- **Under compaction** the engine-level run keeps one full merge of the whole data set running for the entire measurement (`merges-started` ≥ 1; a full merge of this data takes about 2.4 s, longer than the timed run). Each full merge rewrites every live record, so the merge load does not fade once the garbage is gone. The end-to-end run completed 3 merges during its mixed run.

Raw engine output (abridged):

```text
BenchmarkGet-10                                  1000000    1174 ns/op   851700 ops/s     29042 p99-ns/op   660 B/op  2 allocs/op
BenchmarkPut-10                                   338414    4327 ns/op   231106 ops/s   1386459 p99-ns/op   831 B/op  6 allocs/op
BenchmarkMixed-10                                 683706    1591 ns/op   628708 ops/s    516250 p99-ns/op   620 B/op  3 allocs/op
BenchmarkMixedDuringCompaction/compaction=off-10  832258    1427 ns/op   700812 ops/s    450458 p99-ns/op   645 B/op  3 allocs/op
BenchmarkMixedDuringCompaction/compaction=on-10   527366    1970 ns/op   507520 ops/s    692125 p99-ns/op   812 B/op  3 allocs/op  1 merges-started
```

## Extensions (DD 4.1, "Вимірювання розширень")

### Group commit

`BenchmarkPutAlways`: PUT under `sync=always` with 50 clients. `group=false` lets one Put into the engine at a time, so every commit batch holds one request and pays its own fsync.

| | ops/s | P99 | fsyncs per PUT |
| --- | ---: | ---: | ---: |
| group commit | 5,280 | 19.7 ms | 0.039 (about 26 writes per fsync) |
| one fsync per write | 227 | 268 ms | 1.000 |

Target "at least several times higher throughput": **met, 23×**. On macOS `File.Sync` is `F_FULLFSYNC`, about 4.4 ms on this SSD, which bounds the one-at-a-time case at about 230 writes/s.

### Hint files

`BenchmarkOpen`: `Open` of 1,000,000 keys (279 MiB, that is 293 MB, in one compaction output) after a full merge.

| | Time per Open | Allocated per Open |
| --- | ---: | ---: |
| from the hint file | 318 ms | 546 MB, 2.0 M allocations |
| full scan (`ignoreHints`) | 378 ms | 217 MB, 1.0 M allocations |

The DD sets no number here, only the comparison. Hints are **16% faster**, much less than the 6.5× less data they read (about 45 bytes per entry, 43 MiB of hint against 279 MiB of data, DD 4.3), for two reasons:

- The data file was just written and sits in the page cache, so the full scan reads from memory at memory speed. A cold start after a reboot would favour hints far more; this benchmark does not measure that.
- Hint replay allocates twice per key against once for the scan, so KeyDir building, not I/O, dominates both runs. Trimming that allocation is a possible improvement; it is not part of G9.

### Segment hint files

Recorded for group G11 on 2026-12-11, same setup. `BenchmarkOpen/segment-hints` and `BenchmarkOpen/segment-scan`: `Open` of 1,000,000 keys (279 MiB) in five 64 MiB segments with no merge. The engine that wrote the data also wrote the hints of the four sealed segments (DD 2.2.3), so the fifth segment, active when it closed, has no hint and is last in replay order: `Open` with hints reads it in full (23 MiB, 8% of the data), as a restart after writing would. Mean of 10 runs:

| | Time per Open | Allocated per Open |
| --- | ---: | ---: |
| from segment hints | 322 ms | 489 MB, 1.9 M allocations |
| full scan (`ignoreHints`) | 362 ms | 217 MB, 1.0 M allocations |

DD 4.1 target "with segment hints `Open` reads only the last segment in full, and takes at most half the time": the first half is **met** (the four hinted segments are not read, which `TestSegmentHint_StartupReadsHintsNotSegments` checks); the time target is **not met**: hints are **11% faster**, not 2×. A CPU profile of the `Open` loop shows why, and it is the same as for the compaction hint above:

- About 60% of `Open`'s CPU is inserting a million keys into the KeyDir map, which both paths do; reading is a small share because the segments were just written and sit in the page cache. A cold start after a reboot would favour hints far more; this benchmark does not measure that.
- Hint replay keeps every entry aside until the whole hint is trusted (DD 2.4.6) and clones each key, so it allocates more than twice what the scan does, and the extra garbage collection takes back part of what the shorter reads save.

Making hint replay allocate less, and sizing the KeyDir map from the hint's entry count, are possible improvements; they change the reading path of G6, not the segment hints this group adds, so they are left out of G11.

### Incremental compaction

`BenchmarkCompactStepVsFull`: the same data for both modes, rebuilt for each of 3 runs (the table shows the last run's figures; the time per merge is the mean of the 3): 199 MiB in 17 files (12.5 MiB segments), 50% garbage, spread unevenly (old files about a quarter garbage, newer files mostly superseded updates of a hot tenth of the keys). `CompactMaxBytes` is 50 MiB. Steps run until none is admissible; four clients keep up a light 90% GET / 10% PUT load during the merge.

| | Steps | Written / reclaimed | Written | Reclaimed | Peak extra disk | Peak heap objects | GET P99 | PUT P99 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| steps | 3 | **0.48** | 40.6 MiB | 84.4 MiB | **8.9 MiB** | 51 MiB | 0.018 ms | 0.127 ms |
| one full merge | 1 | 0.95 | 97.4 MiB | 102.6 MiB | 97.4 MiB | 161 MiB | 0.019 ms | 0.132 ms |

Targets: steps write less per reclaimed byte (**met**: half as much) and need at most `CompactMaxBytes` extra disk (**met**: 8.9 MiB against 50 MiB). Steps reclaim 82% of what the full merge does: they leave the cold files, whose garbage share is below the 50% a window must free (DD 2.5.8), which is the point of the policy. Written and reclaimed bytes include the hint files; reclaimed is bytes removed minus bytes written by the merge, so the light load's own appends do not count. "Peak heap objects" is the largest heap-objects reading (sampled every millisecond, unswept garbage included) above the live heap before the merge; it also holds the load clients' garbage and depends on GC pacing, so it shows the direction (steps hold a window's keys, a full merge all of them), not an exact merge footprint.

## Memory (DD 4.3)

`BenchmarkOpen/memory`: live heap after a full GC, before and after `Open` of 1,000,000 keys of 16 bytes.

| | Value | Target |
| --- | ---: | --- |
| Heap held by the open engine | 111.2 MiB (116.6 B per key) | ~100–150 MB for 1M keys: **met** |
| DD 4.3 formula N × (key + 48 B) | 61.0 MiB | not a target: excludes Go map overhead |

The gap to the formula is the Go map's buckets and the key strings' headers, which DD 4.3 says the formula leaves out. Keys up to 32 bytes, the DD's upper bound, would add about 15 MiB per million keys.
