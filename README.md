# TinyCask

A small key-value database in Go, built the way [Bitcask](https://riak.com/assets/bitcask-intro.pdf) is: every write is appended to a log file on disk, and a hash map in memory remembers where the newest value of each key lives. It speaks a subset of the Redis protocol (RESP2), so `redis-cli` and `redis-benchmark` work as clients.

The runtime code uses only the Go standard library. Four extensions go beyond the basic Bitcask design: **hint files** for fast startup, **group commit** that shares one `fsync` among concurrent writers, **incremental compaction** that reclaims space in bounded steps, and **hint files for sealed segments**, written in the background, so startup reads in full only the newest segment.

## How it works, interactively

**[Open the interactive explainer →](https://maks9m.github.io/TinyCask/guide/)**

The explainer walks through the whole design: the record format byte by byte, crash recovery, compaction, locking, fsync and durability, the network protocol and the testing strategy. It includes a working model of the database you can write to, crash, compact and corrupt in your browser.

![KeyDir in memory points at the newest record of each key in an append-only file on disk](docs/guide/big-idea.png)

[![The simulator: buttons for PUT, GET, DELETE, compaction, crashes and bit rot, with the files on disk and the KeyDir shown live](docs/guide/simulator.png)](https://maks9m.github.io/TinyCask/guide/#sim)

## The design in one minute

- **Append-only log.** PUT and DELETE append a record (a 21-byte header with a CRC32 checksum, then the key and value) to the active segment file. Nothing on disk is changed in place.
- **KeyDir.** An in-memory hash map from each key to the file and offset of its newest record. A GET is one map lookup and one disk read.
- **Segments.** The log is split into files of up to 64 MiB. A full file is synced, sealed and never written again.
- **Compaction.** A merge copies only the live records of sealed files into a new file and deletes the old ones, so overwritten and deleted data stops taking disk space. A full merge covers every sealed file; a step covers a bounded run of adjacent files with the most garbage. The merge writes a hint file next to its output.
- **Crash recovery.** On startup the files are replayed in order to rebuild KeyDir, using a file's hint file instead of its data when the hint can be trusted. Every sealed file has one: a merge writes the hint of its output, and a background writer writes the hint of each segment once it is sealed. The newest segment is always read in full. A record torn by a crash at the end of the newest file is cut off; damage anywhere else stops the database from opening rather than silently losing data.

The trade-off: every key must fit in RAM, and there are no range queries.

## Quick start

Requirements: Go 1.27 on macOS or Linux. `redis-cli` is the easiest client.

```bash
make build
./bin/tinycask -dir ./data          # listens on :6380
```

```bash
redis-cli -p 6380 SET user ann      # OK
redis-cli -p 6380 GET user          # "ann"
redis-cli -p 6380 DEL user          # (integer) 1
redis-cli -p 6380 INFO              # keys, segments, disk_bytes, live_bytes, garbage_ratio, read_only, compactions
```

`Ctrl+C` or `SIGTERM` stops it cleanly: it stops accepting, lets running commands finish (up to 5 s) and closes the engine. A second server on the same directory refuses to start (the `LOCK` file).

## Commands

| Command | Reply |
| --- | --- |
| `PING [msg]` | `PONG`, or `msg` |
| `SET key value` / `PUT key value` | `OK` |
| `GET key` | the value, or nil if absent |
| `DEL key` / `DELETE key` | `1` if deleted, `0` if absent |
| `COMPACT` | `OK` when a full merge finishes; `ERR busy` if one is running |
| `INFO` | `name:value` lines with the engine's counters |
| `QUIT` | `OK`, then the connection closes |

Errors are `-ERR <code> <detail>`, with the codes `no_space`, `read_only`, `io_error`, `invalid_argument`, `corrupt`, `busy`, `unknown_command`, `protocol` and `internal` (ARCHITECTURE §9). `corrupt` means stored bytes failed validation; `io_error` means a disk operation failed and nothing was checked.

**Differences from Redis** (DD 2.1.1):

1. An empty key is rejected (`invalid_argument`); Redis accepts `SET "" v`.
2. `DEL` takes exactly one key and replies `1` or `0`.
3. Inline requests are split on runs of spaces and tabs, without quotes.
4. `PUT` and `DELETE` are TinyCask's own names for `SET` and `DEL`.
5. Every other Redis command, `CONFIG` included, gets `unknown_command`. `redis-benchmark` sends `CONFIG GET` first, prints a warning and carries on.
6. `COMPACT` and the `INFO` format are TinyCask's own.

DD 2.1.1 items 7–12 add the parser limits, syntax rules, wrong-arity replies, error texts and pipelining behaviour that differ from Redis.

## Flags

| Flag | Default | Meaning |
| --- | --- | --- |
| `-addr` | `:6380` | listen address |
| `-dir` | `./data` | data directory (created if missing) |
| `-sync` | `interval` | `always` \| `interval` \| `never` (see below) |
| `-sync-interval` | `1s` | fsync period; valid only with `-sync interval` |
| `-max-segment-size` | `64MiB` | roll threshold (`B`, `KiB`, `MiB`, `GiB`) |
| `-max-key-size` / `-max-value-size` | `1KiB` / `1MiB` | the largest key and value a `SET` accepts |
| `-compact-ratio` | `0.5` | garbage ratio that triggers merge steps, and the share of its size a step must free |
| `-compact-min-bytes` | `16MiB` | no automatic step below this disk size |
| `-compact-max-bytes` | `256MiB` | budget of a merge step's window; a window of one file may exceed it |
| `-compact-interval` | `10s` | how often the trigger is checked; `0` disables it (`COMPACT` still works) |
| `-max-conns` | `1024` | connection limit |
| `-idle-timeout` | `5m` | a connection that sends nothing for this long is closed |
| `-version` | | print the version and exit |

An invalid or contradictory value is a usage error, reported before the data directory is touched (exit code 2; a failed `Open` exits with 1).

## Durability

| `-sync` | When an acknowledged write is on disk | Lost on power failure |
| --- | --- | --- |
| `always` | before the reply; concurrent writers share one `fsync` (group commit) | nothing |
| `interval` (default) | within one `-sync-interval` | at most the last interval |
| `never` | when the OS decides (and at every segment roll, merge and close) | whatever the OS had not written |

Under every policy a process crash (`kill -9`) loses no acknowledged write, and the state after any crash is a prefix of the acknowledged history. A failed `fsync` or a failed cleanup after a failed write makes the store refuse writes (`read_only`) rather than continue on a log it cannot trust. The rules are DD 2.7 and ARCHITECTURE §7.

## Development

| Task | Command |
| --- | --- |
| Build | `make build` |
| Build, vet, lint and test | `make check` |
| Tests (with the race detector) | `make test` |
| One test | `go test -race -count=1 -run 'TestName' ./internal/engine/` |
| Coverage | `make cover` |
| Fuzzing (30 s per target) | `make fuzz`, or `make fuzz FUZZ=FuzzScanLog FUZZTIME=5m` |
| Mutation testing | `make mutate` (Gremlins v0.6.0; `MUTATE_WORKERS=4` to go faster) |
| Engine benchmarks | `make bench` |
| End-to-end benchmarks | `make bench-e2e` (needs `redis-benchmark`) |
| Smoke test of the binary | `make smoke` (needs `redis-cli` and `redis-benchmark`) |

Tools: `golangci-lint` v2 for `make lint`, and `go install github.com/go-gremlins/gremlins/cmd/gremlins@v0.6.0` for `make mutate`.

**How it is tested.** Engine tests run on SimFS, an in-memory file system that models crashes (process crash, power loss keeping a random prefix of unsynced bytes, torn writes, a full disk) and can fail any file-system call once. On top of it: fault-injection and crash tests at every I/O point, property-based tests with `pgregory.net/rapid` (an engine-versus-model test with restarts of both kinds, concurrent writers, group commit, hints, compaction), fuzz targets for the record, log, hint and protocol parsers, and mutation testing with an efficacy above 90%. DD 3.6 maps each rule of the design to the tests that cite it; the table is generated from the tests' comments, and `TestDocs_TraceabilityTableMatchesTests` fails when it drifts. Randomized tests take `-seed`, log it, and replay with the same value.

## Known limitations

- Every key must fit in RAM: about 117 bytes per 16-byte key, measured (see [BENCHMARKS.md](BENCHMARKS.md)).
- No range queries, key listing, TTL, transactions or multi-key commands.
- Startup time grows with the data not covered by a trusted hint file: the newest segment, plus any sealed file whose hint is missing (not written yet) or rejected. With the data in the page cache, hints save only about 10–16% of startup time, because building the in-memory index dominates (see [BENCHMARKS.md](BENCHMARKS.md)).
- With a trusted hint, damage inside a sealed file is found by `GET` (`corrupt`), not at startup.
- `sync=always` throughput is bounded by the device's `fsync` latency, shared across each commit batch.
- A full merge needs free disk space equal to the live data; a step needs at most its window's size (`CompactMaxBytes`, 256 MiB by default).
- Corruption that is not a torn tail stops the database from opening; there is no salvage mode.
- No authentication, TLS, replication or Windows support.

## Documentation

| Document | What it covers |
| --- | --- |
| [Interactive explainer](https://maks9m.github.io/TinyCask/guide/) | The concepts, with diagrams and a simulator |
| [docs/design-doc.md](docs/design-doc.md) | Requirements, v1.4 (in Ukrainian); every rule numbered `DD x.y` |
| [ARCHITECTURE.md](ARCHITECTURE.md) | Packages, on-disk format, flows, locks, durability, wire protocol |
| [BENCHMARKS.md](BENCHMARKS.md) | Measured performance against the DD 4.1 targets |
| [MUTATION.md](MUTATION.md) | Mutation-testing results and every surviving mutant explained |

## Credits

The design follows J. Sheehy and D. Smith, *Bitcask: A Log-Structured Hash Table for Fast Key/Value Data*, Basho Technologies, 2010.
