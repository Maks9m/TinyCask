# TinyCask Architecture

Technical blueprint for the product requirements in [docs/design-doc.md](docs/design-doc.md) (v1.3).

The design doc (**DD**) owns every behaviour rule, numbered `DD <section>.<item>` (e.g. `DD 2.4.4`). This file owns only the **how**: packages, types, steps, locks and file layouts. It cites the DD clause instead of restating a rule. If the two ever disagree, the DD wins and this file gets fixed. Code comments, tests and lint messages cite a DD clause or a section of this file (`ARCHITECTURE §6`), never an unnamed "invariant N".

- Module: `github.com/Maks9m/TinyCask` · Go 1.27 · stdlib only at runtime; `testify` and `rapid` in tests
- Platforms: macOS and Linux (no Windows)

---

## 1. System overview

TinyCask is a single-node Bitcask-style key-value store: every write is appended to a log file, and an in-memory hash map (KeyDir) points each live key at its newest record on disk. A read is one map lookup plus one `pread`. Writes pass through a commit queue whose leader appends a batch of records and, under `sync=always`, fsyncs them once. Compaction rewrites a window of adjacent sealed files into one output that takes the window's place in replay order: a full merge takes every sealed file, a step a bounded window chosen by the garbage it frees. It writes a hint file next to the output, so the next startup can rebuild KeyDir without reading that output.

```text
 redis-cli / redis-benchmark / nc
              │  TCP :6380 (RESP2 subset + inline text)
              ▼
┌───────────────────────────┐
│ internal/server           │  goroutine per connection, parse → dispatch → reply
└─────────────┬─────────────┘
              ▼
┌───────────────────────────┐
│ internal/engine           │  façade: Open/Put/Get/Delete/Compact/Close
│  commit queue · writer    │  recovery (scan, classify, hints, repair)
│  lock · recovery          │  background: fsync ticker, compaction trigger
└───┬───────────┬───────────┘
    │           │            ┌──────────────────────┐
    │           └───────────►│ internal/compactor   │ merge sealed files, write hint
    ▼                        └───┬──────────────┬───┘
┌──────────────────┐             │              │
│ internal/index   │◄────────────┘              ▼
│ KeyDir (RWMutex) │             ┌──────────────────────────┐
└──────────────────┘             │ internal/storage         │ record + hint codecs,
                                 │ scanner, stop classifier │ file set (Store)
                                 └────────────┬─────────────┘
                                              ▼
                                 ┌──────────────────────────┐
                                 │ internal/vfs             │ FS + File interfaces
                                 │  OSFS │ simfs.SimFS      │ real disk │ fault injection
                                 └──────────────────────────┘
```

## 2. Package layout and dependency rules

```text
cmd/tinycask/            main: flags, logging, wiring, signals
internal/vfs/            FS and File interfaces, OSFS, sentinel errors
internal/vfs/simfs/      in-memory FS with deterministic fault injection (tests only)
internal/vfs/vfstest/    conformance suite run against OSFS and SimFS (imported only by tests)
internal/index/          KeyDir
internal/storage/        record codec, hint codec, hint-file writer, file naming, segment, file set (Store), scanner, stop classifier
internal/compactor/      merge algorithm, building the output's hint
internal/engine/         façade, commit queue, recovery, durability, compaction scheduling, segment hint writer, errors
internal/server/         RESP parser/writer, TCP server, command dispatch
scripts/                 smoke.sh, bench.sh (redis-benchmark driver)
```

Allowed imports (anything not listed is forbidden):

| Package | May import (besides stdlib) |
| --- | --- |
| `vfs` | nothing |
| `vfs/simfs` | `vfs` |
| `vfs/vfstest` | `vfs` (and `testing`) |
| `index` | nothing |
| `storage` | `vfs` |
| `compactor` | `storage`, `index` |
| `engine` | `storage`, `index`, `compactor`, `vfs` |
| `server` | `engine` (error sentinels and `Stats` only; the store itself is a consumer-defined interface) |
| `cmd/tinycask` | `engine`, `server`, `vfs` |

Hard rules (each is enforced by `depguard` in `.golangci.yml` or by review):

- **R-IO.** All disk I/O goes through `vfs.FS`. `os` file functions, `syscall` and `io/ioutil` appear only in `internal/vfs/osfs*.go` (and `os` for flags/signals in `cmd/`).
- **R-SIM.** `simfs` and `vfstest` are imported only from `_test.go` files.
- **R-SRV.** `server` never imports `storage`, `index`, `compactor` or `vfs`.
- **R-STATE.** No package-level mutable state. No `init()` side effects.

## 3. On-disk format and vocabulary

There is no SQL database and there are no migrations. The schema is the record layout, the hint layout and the data-directory layout below. The record format is **v1 and frozen**: a golden-file test pins its exact bytes, and an incompatible change requires a new file extension plus a DD update.

### 3.1 Record (frame)

Layout and validity rules: **DD 2.2.1**. Implementation notes:

- Constants for the header size (21) and the field offsets live in `storage/record.go`, with a compile-time check that the offsets add up to the header size.
- The decoder checks structure only (DD 2.2.1). The rules it can report are the `violation` constants in `storage/errors.go`; tests pick cases by those names.
- No allocation is sized from a length read on disk before that length is checked against the bytes remaining in the file (scanner) or the file size (`segment.readAt`).
- `Encode` checks structure only. The size limits (DD 2.8.2) are checked by the engine before encoding, in `Put` only.

### 3.2 Hint file

Layout and trust rules: **DD 2.2.2** (format v2, magic `TCHINT02`) and **DD 2.4.6**. Implementation: `storage/hint.go` holds the layout and the `HintWriter`, `storage/hint_read.go` the reader, `storage/hint_file.go` the one code path that puts a hint on disk (`Store.writeHintFile`) and the segment hint builder.

- Header 32 B (magic, `DataFileID`, `IntervalLo`, `IntervalHi`, `DataFileSize`, CRC); entry 29 B + key, carrying the record's `Type` (1 = PUT, 2 = tombstone with `ValSize = 0`); trailer 16 B. A golden test pins the bytes (`testdata/hint_v2.hex`, computed outside the Go code). Hint v1 is retired: its magic fails the header check, under its own rule name so the log says why.
- `HintWriter` collects one entry per record (for an output, each copied PUT or kept tombstone) and writes the header and trailer in `Finish(data FileName, dataSize int64)`.
- `Store.writeHintFile(data, dataSize, w)` writes the whole hint to `<hint>.tmp` with one `Write`, then `Sync`, `Close`, `Rename`, `SyncDir` (DD 2.7.2). A failed `Sync` or `SyncDir` damages the store; any other failure removes the `.tmp` and leaves the store writable. Both writers use it: `CompactOutput.WriteHint` (§5.5 step 4) and `Store.WriteSegmentHint`. `FileName.Hint`, `HintTmp` and `DataFile` map a data file to its hint names and back; no other code derives them.
- `ReadHint(f vfs.File, data FileName, dataSize int64, fn func(HintEntry) error) error` streams entries in bounded chunks and applies every trust check, including that the header's ID and interval equal `data`'s and that the entries tile the data file exactly. Any failure returns an error wrapping `storage.ErrBadHint`; the caller falls back to a full scan.
- **Segment hints** (DD 2.2.3, the fourth extension): the same v2 format for a sealed `seg_<id>.data`, with header ID and interval `id, id, id`. `Store.WriteSegmentHint(ctx, id)` scans the sealed segment from offset 0 through the file set, checking every record as recovery does (a bad record means no hint: `ErrCorrupt`), builds the `HintWriter` and calls `writeHintFile`. If a merge drops the segment meanwhile, the scan fails with `ErrFileNotFound`, or the finished hint is removed again: `Drop` takes a file out of the set before it deletes the file's hint, so either `Drop` or the writer's check after the rename sees the hint (DD 2.2.3.5). The engine's background writer calls it (§5.8). Recovery never uses the hint of the segment that is last in replay order (DD 2.4.6), because that segment is scanned for the torn-tail rule.

### 3.3 Data directory

| File | Meaning |
| --- | --- |
| `seg_<id>.data` | Segment, interval `[id, id]`. The segment with the highest ID is the active one. |
| `compact_<lo>_<hi>_<id>.data` | Compaction output of the window that occupied `[lo, hi]`. It takes the window's place in replay order and supersedes every data file with a lower ID whose interval lies inside `[lo, hi]` (DD 2.4.2). |
| `compact_<lo>_<hi>_<id>.tmp` | Unfinished compaction. Deleted at startup. |
| `compact_<lo>_<hi>_<id>.hint` | Hint file of the output with the same base name. |
| `compact_<lo>_<hi>_<id>.hint.tmp` | Unfinished hint. Deleted at startup. |
| `seg_<id>.hint` | Hint file of the sealed segment `seg_<id>.data` (DD 2.2.3). Never written for the active segment. |
| `seg_<id>.hint.tmp` | Unfinished segment hint. Deleted at startup. |
| `LOCK` | Exclusive advisory lock held for the engine's lifetime. |

`<id>`, `<lo>` and `<hi>` are `uint32`s rendered as 10 zero-padded decimal digits, and a compaction name must satisfy `lo ≤ hi < id`. Segments and outputs take IDs from one counter that only grows; gaps are normal. Name handling: DD 2.1 (Storage items 4, 5, 8). `storage.ParseFileName` has three outcomes: a TinyCask file, not a TinyCask file (ignored), malformed (`ErrBadFileName`: a bad number, `lo ≤ hi < id` broken, or the retired `compact_<id>.*` form). `storage.FileName` carries `Kind`, `ID`, `Lo` and `Hi`; `FileName.Interval()` is the one helper that gives a file's interval (`[ID, ID]` for a segment), and no other code derives it.

### 3.4 Glossary

One word per concept, in code, comments, tests and both documents.

| Term | Ukrainian (DD) | Meaning | Not to be used for |
| --- | --- | --- | --- |
| data file | файл даних | any file holding records: `seg_` or `compact_` | — |
| segment | сегмент | only a `seg_<id>.data` file | compaction outputs |
| active segment | активний сегмент | the one segment that takes appends | — |
| sealed | закритий | a data file that takes no more appends **and has been fsynced** | "immutable", "inactive" |
| record / frame | кадр | the on-disk encoding of one PUT or DELETE | network messages |
| request | запит | one client message on the wire | disk records |
| entry | запис KeyDir | a KeyDir value (`index.Entry`) or a hint-file entry | — |
| read-only | read-only | the engine mode in which writes are refused | file handles (say "read-write handle" or "handle opened for reading") |
| hint file | hint-файл | `compact_<lo>_<hi>_<id>.hint` or `seg_<id>.hint` | — |
| commit batch | пакет | the requests one commit-queue leader processes together | — |
| torn tail | обірваний хвіст | an early stop classified as torn by DD 2.4.4 | any other damage |
| interval | інтервал | the positions `[Lo, Hi]` a data file occupies in replay order (DD 2.1, Storage item 8); `[ID, ID]` for a segment | the file ID |
| replay order | порядок відтворення | data files by ascending interval, the active segment last; records by (interval, offset) | ID order |
| window | вікно | a non-empty run of sealed files, adjacent in replay order, that one compaction rewrites (DD 2.5) | — |
| full merge / step | повне злиття / крок злиття | a compaction of every sealed file after a roll (`Compact`) / of a bounded window chosen by DD 2.5.8 (`CompactStep`) | — |
| stale PUT | застарілий кадр PUT | a PUT record KeyDir no longer points at; a file holds `Size − Live − Tomb` bytes of them | tombstones |
| clean predecessors | чисті попередники | no file before the window in replay order holds a stale PUT (DD 2.5) | — |
| file counters | лічильники файлів | a data file's `Size`, `Live` and `Tomb` (DD 2.5) | the engine-wide `liveBytes`/`diskBytes` |

## 4. In-memory data model

```go
// internal/index
type Entry struct {           // DD 2.1 (named CommandIndex before v1.2)
    FileID      uint32
    ValueSize   uint32
    ValueOffset int64
    Timestamp   uint64
}
```

- `RecordOffset = ValueOffset - 21 - len(key)`, `RecordSize = 21 + len(key) + ValueSize`. Helpers for both live next to the codec in `storage`; nobody re-derives them by hand.
- KeyDir operations: `Get`, `Put` (returns the previous entry), `Delete` (returns the previous entry), `Len`, `UpdateIf(key, cond, new)`, and `UpdateIfBatch(items, onSwap)`, which applies up to 1024 swaps under one `Lock()` for the compactor (DD 2.5.5). Each item names the entry it expects (`From`) and its replacement (`To`); it applies only if the key's current entry has exactly `From`'s `(FileID, ValueOffset)`. `onSwap` (may be nil) is told each swap that applied, under the lock, and must only do arithmetic. KeyDir owns its `RWMutex` and never does I/O.
- Engine counters (atomics): `liveBytes` = total size of the records KeyDir points at; `diskBytes` = total size of all data files (hint files excluded). Garbage ratio = `1 - liveBytes/diskBytes`.
- File counters (DD 2.5), `engine/counters.go`: one `fileCounters{Size, Live, Tomb int64}` per data file ID. `Size` grows with every append and is set when a file is recovered or an output is committed; `Live` is the size of the PUT records KeyDir points at in that file; `Tomb` is the size of its tombstone records. The sum of `Live` over all files equals `liveBytes`.
- One helper, `applyLocked(key, newEntry|tombstone)`, updates KeyDir, `liveBytes` and the file counters together: it moves the record's size into `Live` of its file and out of `Live` of the entry it replaces, and adds a tombstone's size to `Tomb` of its file. The commit leader, replay and hint loading go through it. The compaction swap does not (it runs without the writer lock); its transfer is applied when the compaction ends (§5.5 step 7).

## 5. Core flows

Each flow lists the steps in code order and cites the DD clause that sets the rule.

### 5.1 Commit path (Put and Delete) — DD 2.3.1

`engine/commit.go`. A request is `{op, key, frame, result chan}`.

1. `Put`/`Delete` validate the arguments (DD 2.3.1.1, DD 2.8.2) and encode the frame outside any lock.
2. Push the request onto the commit queue (a slice guarded by `queueMu`). If it is now first in the queue, this goroutine is the leader; otherwise it waits on its result channel.
3. The leader takes the **writer lock** and pops a batch: everything queued, capped at 128 requests or 4 MiB of frames.
4. For each request in order: `writableLocked()` (closed? store refusing writes?) → precondition (Delete: the key exists in KeyDir or in an earlier batch entry, tracked in a small per-batch overlay map) → roll if `active.size + len(frame) > MaxSegmentSize` (§5.6) → `Store.Append(frame)`. Test hook `afterAppend` runs here.
5. `sync=always`: one `Store.SyncActive()` for the batch.
6. `applyLocked` for every written request, in order.
7. Release the writer lock, send each request its result, and hand leadership to the new head of the queue (if any).
8. Failures (DD 2.3.1.7):
   - a failed append is truncated by `Store.Append` itself;
   - if the store now refuses writes (failed truncate or sync), every request of the batch not yet acknowledged gets `ErrReadOnly` and nothing of the batch is applied to KeyDir.

`sync=interval` and `sync=never` use the same path without step 5, so there is exactly one place where the ordering rule (DD 2.3.1.5) and its hook live.

### 5.2 Get — DD 2.3.2

1. Reject an empty key. `KeyDir.Get(key)`; miss → `ErrKeyNotFound`. Test hook `afterLookup` runs here.
2. `Store.ReadAt(FileID, RecordOffset, RecordSize)`: one `pread` of the whole record. A failed `pread` → `ErrIO` (DD 2.3.3.4).
3. `storage.Decode` (structure + CRC) and compare the stored key → return a copy of the value. Any failure → `ErrCorrupt`.
4. `storage.ErrFileNotFound` (a compaction dropped the file between steps 1 and 2) → go to step 1. After the third attempt → `ErrCorrupt`.

Get never takes the writer lock.

### 5.3 Delete — DD 2.3.1

Delete is a commit-path request (§5.1) with a tombstone frame. Its precondition is checked by the leader under the writer lock; the hook `afterDeleteCheck` runs between the check and the append.

### 5.4 Open (recovery) — DD 2.4

`engine/recovery.go`. Nothing on disk changes before step 5.

1. `MkdirAll(dir)`, then `SyncDir` the parent of every directory on the path, existing ones included: an earlier `Open` may have created them and failed or crashed before its sync, and nothing on disk tells which (DD 2.7.2). Take `LOCK` (held → `ErrLocked`).
2. `List` → `planRecovery` (DD 2.4.2):
   - parse names (malformed → `ErrCorrupt` wrapping `storage.ErrBadFileName`);
   - a data file is **superseded** if a `compact_` file with a higher ID has an interval that contains its interval (for equal intervals the higher ID wins). Containment is transitive, so it does not matter whether the superseding output itself survives;
   - mark for removal every `*.tmp` (segment hint `.tmp` files included), every superseded data file, and every hint of either kind whose data file does not survive (superseded or missing);
   - sort the surviving data files by interval. If two of them overlap, or two share an ID (KeyDir could not tell them apart), fail with `ErrCorrupt`: merges never produce either. Nothing on disk has changed yet;
   - the result is the replay list, each data file (output or segment) paired with its hint, if it has one.
3. Replay (`replay`, read-only: it returns a pending cut, the rejected hints and the segments that need a hint). For each file in the replay list:
   - a file with a hint, unless it is a segment and last in replay order: `storage.ReadHint`; on success feed every entry (PUT or tombstone) to `applyLocked` and skip the scan. On `ErrBadHint`, log a warning, mark the hint for removal and scan instead. (The `ignoreHints` test option forces the scan and leaves hints alone.) Every surviving data file uses its own hint.
   - Otherwise scan from offset 0 with `storage.Scanner` (no limits, §3.1): PUT → `applyLocked(entry)`, tombstone → `applyLocked(tombstone)`. The last segment in replay order is always scanned, because the torn-tail rule needs its bytes (DD 2.2.3.6); its hint stays for the next `Open`, when the segment is no longer last.
   - On an early stop: `storage.ClassifyStop(f, stopOffset, size)` returns `TornTail` or `Damaged`. It is a pure function over the file's bytes: it searches every offset after the stop for a whole valid record, reading in bounded chunks. `TornTail` is accepted only for the last file in replay order and only if it is a `seg_` file (DD 2.4.4); it is recorded as a pending cut, and that segment's hint, which no longer tiles it, is marked for removal. Anything else fails `Open` with `ErrCorrupt` naming the file and offset.
   - Every segment that ends without a hint (none, rejected, or removed with a cut) is noted for the hint writer.
4. `applyLocked` rebuilds `liveBytes` and the file counters (§4) as it goes; a file's `Size` is its size after the pending cut, if any. From a hint, `Size` is the hint's `DataFileSize`; the counters are the same either way.
5. Apply (DD 2.4.5): remove the marked files and `SyncDir` (only if any were removed); truncate the pending cut and `Sync` it; `Store.Register(name)` for every replayed file (open, `Sync`, mark sealed: §6). Registering changes no directory entry; the next `SyncDir` is step 6's.
6. `Store.CreateActive(nextID)`, where `nextID` is one above every number in any file name (an `ID`, `Lo` or `Hi`, `*.tmp` and hints included, so a reserved ID is never reused), or 1; `SyncDir`; set `diskBytes`. The engine's ID counter continues from `nextID + 1`. Queue the segments noted in step 3 for the hint writer.
7. Start the background goroutines (fsync ticker, compaction trigger, segment hint writer, DD 2.4.7).

Startup always creates a fresh active segment and never appends to a file from a previous run. Every error leaving `Open` is translated (§8).

### 5.5 Compaction — DD 2.5

Two modes share every step (DD 2.5): a **full merge** (`Compact`, the `COMPACT` command) and a **step** (`CompactStep`, the automatic trigger). Single-flight across both: a second request of either kind returns `ErrCompactionRunning`.

Engine side (`engine/compact.go`, `engine/window.go`):

1. Under the writer lock:
   - full merge: reserve `M` from the engine's ID counter (the one rolls use), then roll the active segment (§5.6), so the new active segment's ID is above `M` (DD 2.5.1); the window is every sealed file, `Store.SealedFiles()` in replay order;
   - step: no roll. `selectWindow` (DD 2.5.8, below) picks the window from the sealed files' counters; if no window is admissible, `CompactStep` returns `false` and changes nothing (no ID is used); otherwise reserve `M` from the same counter;
   - compute the clean-predecessors flag from the counters of the files before the window (a full merge always has it);
   - the output is `compact_<Lo>_<Hi>_<M>`, where `[Lo, Hi]` is the union of the window's intervals.

Compactor side (`compactor.Run`), no writer lock held:

2. Create `compact_<Lo>_<Hi>_<M>.tmp`. Scan the window in replay order (no limits) and copy with one `Write` per record:
   - a PUT iff `KeyDir.Get(key)` equals exactly this record's `(FileID, ValueOffset)`: add a hint entry and a pending swap `(key, From = old entry, To = copy)`;
   - a tombstone iff its key is absent from KeyDir **and** the window has no clean predecessors (DD 2.5.2): add a hint entry, no swap;
   - drop everything else. Test hook `afterCopy`. An empty output is still committed: its name records that it supersedes the window.
3. Unless the policy is `always`, `Store.SyncActive()` (`Job.SyncActive`): the copy dropped every record that KeyDir shows replaced, and the replacing record may lie unsynced in the active segment, which a step does not roll and a full merge's writes land in. Without this fsync a power loss after the commit could lose the newer record while the old one is already unreachable (DD 2.7.1). Under `always` KeyDir points only at synced records. Then `Sync` the output, `Rename` to `.data`, `SyncDir`. From this instant the output supersedes the window on disk.
4. Write the `.hint.tmp` from the `HintWriter`, `Sync`, `Rename` to `.hint`, `SyncDir`. A non-sync failure here removes the `.hint.tmp` and continues without a hint (DD 2.5.4).
5. `Store.Register` the output as a sealed file. Its ID may be above the active segment's; the Store orders it by interval (§6).
6. Swap the index with `KeyDir.UpdateIfBatch` in batches of ≤ 1024 keys, on an exact `(FileID, ValueOffset)` match with `From` (DD 2.5.5). The old condition `FileID < M` would be wrong: a step does not roll, so the active segment's ID may be below `M`. The compactor sums the record sizes of the swaps that applied. Test hook `afterSwap`.
7. `Store.Drop(window)` (after this, readers holding an old entry get `ErrFileNotFound` and retry), delete the window's files and their hints (output and segment hints, DD 2.2.3.5) in any order, `SyncDir`. No order matters: recovery removes a hint whose data file is gone and a data file a committed output supersedes (§5.4 step 2), so no crash leaves a hint trusted for a file that no longer exists. Back in the engine, under the writer lock: the output's counters get `Size` = its size, `Live` += the swapped bytes, `Tomb` = the copied tombstone bytes; the window's counters are deleted; `diskBytes` is recomputed.

Failure handling (DD 2.5.7): a failed `Sync`/`SyncDir` anywhere makes the store refuse writes, which makes the engine read-only (§6). Any other error or a context cancellation before step 3 deletes the `.tmp` and leaves everything as it was. After step 3, a failed `Register` or swap also makes the store refuse writes (`Store.Damage`): the output supersedes the window on disk but is not served, and a later step could write an output nested in it with a higher ID, which recovery rejects. A reopen brings memory and disk back in step. A failed remove of an input does not: recovery removes leftovers.

Why it is safe (rules in DD 2.5, "safety invariants"):
- The output takes its window's place in replay order and keeps the records in their original order, so the records that survive are a subsequence of the log in the same order.
- A tombstone is dropped only when no older PUT of its key can survive outside the window: the key has a newer live PUT, or the window has clean predecessors (every older PUT of the key is in the window and is dropped with it).
- Writes during a merge go to the active segment, which comes after every window in replay order, and the exact-match swap never touches a key changed after its copy.
- The interval is in the output's name, so the data and the supersession become durable with one rename; recovery removes whatever is left of the window.
- The output is fsynced before the rename, because after the rename the inputs may be deleted; so is the active segment, because a dropped record's replacement may lie there.
- A hint is trusted only if its ID and interval match the name and it tiles the data file exactly, so a stale or partial hint is never used.

Window selection (`engine/window.go`): `selectWindow` is a pure function over the sealed files' `(Size, Live, Tomb)` in replay order, the budget `CompactMaxBytes` and the ratio `CompactRatio`. It tries every contiguous window (quadratic in the number of sealed files, which is small), computes `R(W)` with or without tombstones depending on clean predecessors (a prefix check), keeps the admissible windows of DD 2.5.8, and returns the one with the largest `R(W)`, then the smallest total size, then the oldest.

Trigger: a ticker (default 10 s) checks garbage ratio ≥ `CompactRatio` and `diskBytes` ≥ `CompactMinBytes`; while both hold, it runs `CompactStep` again, until no window qualifies, the context ends or a step fails. The `COMPACT` command runs a full merge unconditionally and waits for it.

### 5.6 Roll

`Store.Roll(nextID)`:
1. Seal the active segment (`Sync`, then mark sealed).
2. `Create` the next segment.
3. `SyncDir`.

If no next ID exists (`uint32` exhausted), `Roll` returns `storage.ErrIDsExhausted` and marks the store as refusing writes (DD 2.1, Storage item 7).

After a successful roll, the engine (`rollLocked`, under the writer lock) queues the segment it sealed for the hint writer (§5.8). Queueing never blocks.

### 5.7 Close

1. Cancel the background context and wait for its goroutines (fsync ticker, compaction trigger, segment hint writer). A hint being written finishes its current call and is abandoned; the next `Open` queues its segment again.
2. Under the writer lock: cancel a running compaction and mark the engine closed. There is no separate drain: a commit leader checks the closed flag under the same lock, so every request still queued gets `ErrClosed` from its leader.
3. Without the writer lock, wait for the cancelled compaction to finish (it takes the lock to clean up and removes its `.tmp`).
4. Under the writer lock: `Sync` the active segment, close all files, release `LOCK`.

Later calls return `ErrClosed`, and `Close` is idempotent. A `Get` that races `Close` returns its value or `ErrClosed`: `Store.ReadAt` is safe concurrently with `Store.Close`.

### 5.8 Segment hint writer — DD 2.2.3

`engine/segment_hints.go`. One goroutine, started with the other background tasks (§5.4 step 7) and stopped by `Close` (§5.7 step 1).

1. The queue is a slice of segment IDs guarded by its own leaf mutex, plus a wake channel with room for one signal, so a push never blocks. A roll pushes the segment it sealed (§5.6); `Open` pushes every sealed segment left without a hint (§5.4 step 3).
2. The loop pops one ID at a time until the queue is empty, then waits for the next push or for its context to end.
3. For each ID: if the store refuses writes, skip it (DD 2.2.3.4). Otherwise `Store.WriteSegmentHint` (§3.2), with no engine lock held: it reads through the file set, never under the writer lock or `KeyDir.mu`, so it blocks neither commits, rolls nor `Get`.
4. Outcomes: success; `ErrFileNotFound` (a merge dropped the segment, and its hint with it), ignored; a canceled context (`Close`), ignored; a failed `Sync` or `SyncDir` damages the store, so the engine is read-only and an error is logged (DD 2.7.3); any other failure is logged as a warning and only means the next `Open` scans the segment and queues it again.

The test option `manualSegmentHints` starts no goroutine; the queue still fills, and a test drains it on its own goroutine (`writeSegmentHints`), so a SimFS fault armed by call count hits the call the test means.

## 6. Concurrency model

| Lock | Owner | Protects | Held during I/O? |
| --- | --- | --- | --- |
| `queueMu` `sync.Mutex` | `engine` | the commit queue slice and leader hand-off | never |
| `segmentHintQueue.mu` `sync.Mutex` | `engine` | the segment hint writer's queue of IDs (§5.8) | never |
| writer `sync.Mutex` | `engine` | a commit batch (appends + sync + matching KeyDir updates), roll, the ID counter, the file counters, compaction start (window selection) and end (counter transfer) | yes (append, batch sync) |
| `KeyDir.mu` `sync.RWMutex` | `index` | the map | **never** |
| `Store.mu` `sync.RWMutex` | `storage` | the file set (ID → open file) | read lock: yes, for the `pread`; write lock: only for map changes |
| `Store.writeMu` `sync.Mutex` | `storage` | the single-writer contract of the active-file calls `Append`/`CreateActive`/`Roll`. `Register` and `Drop` are not under it: the compactor calls them without the writer lock (§5.5), and they never touch the active file, only sealed files and the file map (under `Store.mu`) | yes |

- **Lock order: writer → KeyDir → Store.** Never acquire in the reverse direction. Never call into the engine while holding `KeyDir.mu`. `queueMu` and `segmentHintQueue.mu` are leaves: held only to push or pop, never while taking another lock (a roll pushes to the hint queue under the writer lock).
- `Store.writeMu` is taken with `TryLock`: if a second caller overlaps, the call returns `storage.ErrConcurrentWrite` instead of silently handing out duplicate offsets. The engine's writer lock means this never happens in correct code; tests prove the guard fires.
- **Read-only has one owner:** the store's `damaged` flag. The engine has no flag of its own: `writableLocked()` and `Stats().ReadOnly` both read `Store.Writable()`, so `INFO` can never report a writable engine whose store refuses writes. Every path that can damage the store (failed truncate, failed sync of a file or directory, IDs exhausted) sets the flag inside `storage`.
- **Sealed ⇒ synced:** `Store` has one sealing operation, "`Sync`, then mark sealed", used by `Roll` and `Register`. No other code sets the flag.
- **Store order:** the Store keys files by ID but lists sealed files in replay order, by interval (`Store.SealedFiles`). A new active segment must have the highest ID in the set; a sealed file (a recovered file or a compaction output) may have any free ID, including one above the active segment's (DD 2.1, Storage item 8).
- **ID counter:** the engine holds the next free ID under the writer lock. Rolls and compaction reservations both take from it, so no ID is handed out twice.
- **File counters** (§4) are a map guarded by the writer lock: they change in the commit leader and at the end of a compaction (both under the lock) and during replay (before the engine is shared). They are plain fields, not atomics (DD 2.6): the writer lock keeps the three numbers of a file consistent with each other. Between the swap (step 6) and the end of the compaction (step 7) a commit may already subtract from the output's `Live`; the sum is right once step 7 adds the swapped bytes. Window selection reads the counters under the writer lock, and no swap is pending then, because only one compaction runs at a time.
- The interval fsync grabs the active file under the writer lock, releases it, then calls `Sync` outside the lock so writers are not stalled.
- Files are closed only after they are removed from the Store under its write lock, which guarantees no read is in flight on them.
- **Test hooks:** unexported no-op function fields in the engine's `Options` (`afterAppend`, `afterDeleteCheck`, `afterLookup`, `afterTick`, `afterCompactCheck`, `afterCopy`, `afterSwap`, `afterSegmentHint`), so the engine's public API exposes none. The test options `ignoreHints` (§5.4 step 3) and `manualSegmentHints` (§5.8) are unexported for the same reason. The compactor receives `afterCopy`/`afterSwap` as the exported fields `AfterCopy`/`AfterSwap` of `compactor.Job`, because the engine lives in another package and could not set unexported ones; `compactor.Job` is internal, so they never reach a caller of `engine`. Each marks one point where another goroutine may interleave, and one deterministic test per hook pauses there.
- Goroutines: accept loop, one per connection, fsync ticker (`sync=interval` only), compaction ticker, a running compaction, the segment hint writer (§5.8). Every one is tied to a `context.Context` and a `sync.WaitGroup`; `Close`/shutdown waits for all of them. No goroutine outlives its owner.
- Shared flags (`closed`, compaction-running) and counters are `sync/atomic`.

## 7. Durability

All rules: **DD 2.7** (table, prefix bound, fsync points, fatal fsync). Where each fsync happens in code:

| Rule (DD 2.7.2) | Code |
| --- | --- |
| commit batch under `always` | §5.1 step 5 |
| interval tick | `engine/sync.go` ticker |
| segment before sealing | `Store.Roll` → seal |
| file recovered at startup | `Store.Register` → seal (§5.4 step 5) |
| truncated torn tail | §5.4 step 5 |
| active segment before a merge commits | §5.5 step 3 (not under `always`) |
| compaction output, hint | §5.5 steps 3–4 |
| segment hint, before its rename | `Store.writeHintFile` (§3.2, §5.8) |
| directory after create/rename/delete | `Store.syncDir` after each namespace change; every `Open` syncs the parent of each directory on the data directory's path (§5.4 step 1) |
| Close | §5.7 |

Appends are one unbuffered `Write` per record, so an acknowledged write always survives a process crash. An fsync error is never retried: the store is marked damaged and the engine becomes read-only.

## 8. Error handling

- Engine sentinels: `ErrKeyNotFound`, `ErrInvalidKey`, `ErrKeyTooLarge`, `ErrValueTooLarge`, `ErrNoSpace`, `ErrIO`, `ErrReadOnly`, `ErrClosed`, `ErrCorrupt`, `ErrLocked`, `ErrCompactionRunning` (DD 2.3.3.4). `ErrCorrupt` means bytes that failed validation or a directory that cannot be trusted; `ErrIO` means a failed system call whose data was never checked. The one exception: a `Compact` stopped by the caller's context returns that context's error, wrapped; one stopped by `Close` returns `ErrClosed` (`engine/compact.go`, `compactError`).
- Lower-layer sentinels: `vfs.ErrNoSpace`, `vfs.ErrLocked`, `storage.ErrCorrupt`, `storage.ErrInvalidRecord`, `storage.ErrBadFileName`, `storage.ErrBadHint`, `storage.ErrFileNotFound`, `storage.ErrStoreDamaged`, `storage.ErrNoActiveSegment`, `storage.ErrSegmentOrder`, `storage.ErrIDsExhausted`, `storage.ErrConcurrentWrite`, `storage.ErrStoreClosed`. Those without a row of their own below fall into the last row (`ErrIO`).
- **Translation at the boundary** (`engine/errors.go`) happens in two stages:
  1. If the store refuses writes after the call, the error is `ErrReadOnly` wrapping the cause, whatever the cause was (DD 2.3.3.3). This check is structural, so no table order can make "no space" win.
  2. Otherwise one table maps the cause:

     | Lower-layer error | Engine error |
     | --- | --- |
     | `storage.ErrStoreClosed` | `ErrClosed` |
     | `vfs.ErrNoSpace` | `ErrNoSpace` |
     | `vfs.ErrLocked` | `ErrLocked` |
     | `storage.ErrCorrupt`, `ErrBadFileName`, `ErrFileNotFound` (after Get's last retry) | `ErrCorrupt` |
     | any other lower-layer error (for example a plain I/O error of a rolled-back write or a read, or a directory that cannot be created) | `ErrIO` |

  An error that already is an engine error passes through unchanged. The last row is the catch-all of DD 2.3.3.4: no lower-layer error leaves the engine on its own. Engine code that detects an untrustworthy directory itself (overlapping intervals, a name holding file ID 4294967295) wraps `ErrCorrupt` directly, so it never reaches the catch-all. Guards against states only a bug can produce (an invalid compactor job, an append to a sealed segment) carry no sentinel either, so they also end in this row; tests make them unreachable. The original error stays in the chain (`fmt.Errorf("%w: %w", ...)`).
- Precedence inside an operation: DD 2.3.3.2.
- Each exported engine method's doc comment lists the errors it can return. A table test (operation × injected lower-layer failure → expected engine error) enforces the list and catches the next untranslated error.
- Wrap with `fmt.Errorf("context: %w", err)`; compare with `errors.Is`/`errors.As`, never by string.
- No `panic` on any input from disk or network. `panic` is acceptable only for programmer errors that tests catch (impossible states).
- Every returned error is handled or returned. `Close` errors on write paths are checked. Errors are logged once, at the boundary that handles them (`log/slog`).
- Read-only mode is one-way for the life of the process; a restart runs recovery.

## 9. Wire protocol (API contract)

Commands, reply forms and the differences from Redis: **DD 2.1** and **DD 2.1.1**. Implementation contract:

| Command | Reply |
| --- | --- |
| `PING [msg]` | `+PONG` or bulk `msg` |
| `SET k v` / `PUT k v` | `+OK` |
| `GET k` | bulk value, or `$-1` if absent |
| `DEL k` / `DELETE k` | `:1` deleted, `:0` absent (exactly one key) |
| `COMPACT` | `+OK` when the merge finishes; `-ERR busy` if one is running |
| `INFO` | bulk string of `name:value` lines (DD 2.8.4) |
| `QUIT` | `+OK`, then close |

Errors are `-ERR <code> <detail>`:

| Engine error | Code |
| --- | --- |
| `ErrNoSpace` | `no_space` |
| `ErrReadOnly` | `read_only` |
| `ErrIO` | `io_error` (fixed detail; the cause goes to the log, not the client) |
| `ErrInvalidKey`, `ErrKeyTooLarge`, `ErrValueTooLarge`, wrong argument count | `invalid_argument` |
| `ErrCorrupt` | `corrupt` |
| `ErrCompactionRunning` | `busy` |
| unknown command (including `CONFIG`) | `unknown_command` |
| anything else | `internal` (details go to the log, not the client) |

- **Parsing:** a request is either a RESP2 array of bulk strings or one inline line split on runs of spaces and tabs (no quotes). Command names are case-insensitive.
- **Parser limits:** inline line ≤ 64 KiB; ≤ 8 arguments, in an array or an inline line; an argument (a bulk string or an inline word) ≤ the larger of the key and value limits, so the parser never refuses what the write policy allows (the binary sets it from its flags; 1 MiB by default). Limits are checked before allocating. A framing violation gets `-ERR protocol ...` and only that connection is closed. The full list of limits and syntax rules that differ from Redis (bare `LF` rejected, `$004` and `$-0` accepted) is DD 2.1.1 items 7–9.
- **Pipelining:** replies are buffered (16 KiB per connection) and flushed when the read buffer is empty; what a client may rely on is DD 2.1.

**Server behaviour:**
- At most `MaxConns` connections; extra ones are closed immediately.
- Idle read deadline 5 min (`-idle-timeout`); write deadline 10 s (fixed, DD 2.1).
- On SIGINT/SIGTERM: stop accepting, let in-flight commands finish (up to 5 s), then `engine.Close()`.

## 10. Engine API

```go
func Open(fsys vfs.FS, dir string, opts Options) (*Engine, error)
func (e *Engine) Put(key, value []byte) error
func (e *Engine) Get(key []byte) ([]byte, error)
func (e *Engine) Delete(key []byte) error
func (e *Engine) Compact(ctx context.Context) error                // full merge
func (e *Engine) CompactStep(ctx context.Context) (bool, error)    // one step; false if no window is admissible
func (e *Engine) Stats() Stats   // Keys, Segments, DataFiles, LiveBytes, DiskBytes, GarbageRatio, ReadOnly, Compactions (both kinds)
func (e *Engine) Close() error
```

All methods are safe for concurrent use. `Get` returns a slice the caller owns. The engine does not retain `key`/`value` after returning. `Options` rejects impossible values and contradictory ones (a `SyncInterval` with a policy other than `SyncInterval`, DD 2.8.3).

## 11. VFS contract

```go
type FS interface {
    Create(name string) (File, error)      // new file, read + append; fails if it exists
    Open(name string) (File, error)        // existing file, read + append
    Remove(name string) error
    Rename(oldName, newName string) error  // atomic replace
    List(dir string) ([]string, error)     // base names, sorted
    MkdirAll(dir string) error
    SyncDir(dir string) error
    Lock(name string) (io.Closer, error)   // exclusive; ErrLocked if held
}

type File interface {
    io.Writer    // always appends
    io.ReaderAt
    io.Closer
    Sync() error
    Truncate(size int64) error
    Size() (int64, error)
}
```

What both implementations promise (stated in the interface's doc comment):

- A failed `Write` may have applied a prefix of the bytes; the caller truncates.
- `Size` counts bytes written but not yet synced.
- A crash may undo a `Create`, `Rename` or `Remove` that was not followed by `SyncDir` of its directory.
- `MkdirAll` does not make the new directory durable; the caller syncs the parent.

`OSFS` maps `ENOSPC` to `vfs.ErrNoSpace` and implements `Lock` with `flock`.

`simfs.SimFS` keeps files in memory and implements the fault model of DD 3.3:

- **One fault injector:** `FailNth(op, n, err)` with an optional skip count can fail **every** FS and File method (`Create`, `Open`, `Remove`, `Rename`, `List`, `MkdirAll`, `SyncDir`, `Lock`, `Write`, `ReadAt`, `Sync`, `Truncate`, `Size`, `Close`). It fires once and is disarmed if the test's operation finishes first. This replaces the private `faultFS` doubles in the engine and storage tests.
- **Torn write:** a write is cut at global byte N, then the FS crashes.
- **Quota:** a write that does not fit applies a short prefix and returns `vfs.ErrNoSpace`.
- **Restart modes:**
  - `Restart(KeepAll)` simulates a process crash;
  - `Restart(LoseUnsynced)` cuts every file to its synced length;
  - `Restart(KeepUnsyncedPrefix(rng))` keeps a random prefix of each file's unsynced bytes.
- **Directory operations are pending until `SyncDir`:** a power-loss restart undoes the pending ones.
- After a crash every call returns `ErrCrashed` until `Restart`.
- **Inspection:** a bytes-written counter, per-file synced size, and an operation log let tests choose crash points and assert fsync order.

One conformance suite (`vfstest`) runs against both implementations.

## 12. Configuration

| Flag | Default | Meaning |
| --- | --- | --- |
| `-addr` | `:6380` | listen address |
| `-dir` | `./data` | data directory |
| `-sync` | `interval` | `always` \| `interval` \| `never` |
| `-sync-interval` | `1s` | fsync period; valid only with `-sync interval` (DD 2.8.3) |
| `-max-segment-size` | `64MiB` | roll threshold |
| `-max-key-size` / `-max-value-size` | `1KiB` / `1MiB` | write policy for `PUT` (DD 2.8.2) |
| `-compact-ratio` | `0.5` | garbage ratio that triggers steps, and the share of its size a step's window must free (DD 2.5.8); in `(0, 1]` (DD 2.8.5) |
| `-compact-min-bytes` | `16MiB` | no automatic step below this size |
| `-compact-max-bytes` | `256MiB` | `CompactMaxBytes`, the budget of a step's window; a window of one file may exceed it (DD 2.5.8) |
| `-compact-interval` | `10s` | how often the trigger is evaluated (`0` disables) |
| `-max-conns` | `1024` | connection limit |
| `-idle-timeout` | `5m` | a connection that sends nothing for this long is closed |
| `-version` | | print the version and exit |

Every parameter of DD 2.8 has a flag (DD 2.8.1); `tinycask -h` prints them all with their defaults. Invalid or contradictory values produce a usage error before the data directory is touched; exit codes are DD 2.8.6. Tests shrink the size options (for example 4 KiB segments) to exercise rolls and merges quickly.

## 13. Testing architecture

The test plan and the properties are in DD 3; the rule-to-test table is DD 3.6.

| Kind | Where | Notes |
| --- | --- | --- |
| Unit | each package | codec round-trip, golden bytes (record and hint), KeyDir under `-race` with shared keys, parser tables |
| Conformance | `internal/vfs` | `vfstest` for `OSFS` (`t.TempDir()`) and `SimFS` |
| Integration | `internal/engine` | engine + storage + compactor on `SimFS` and on `OSFS` |
| Fault injection | `internal/engine`, `internal/storage` | DD 3.3 scenarios 1–6 through the single `SimFS` injector; every fault point is reached |
| Hook tests | `internal/engine`, `internal/compactor` | one deterministic interleaving per hook (§6) |
| Property-based | `internal/engine`, `internal/storage` | DD 3.4 properties 1–10 with `pgregory.net/rapid`; failing cases saved under `testdata/rapid/` and replayed |
| Fuzz | `storage` (`FuzzDecodeRecord`, `FuzzScanLog`, `FuzzDecodeHint`), `server` (`FuzzParseRequest`) | never panic, never over-allocate; corpus in `testdata/fuzz/` |
| Mutation | core packages | Gremlins v0.6.0 via `make mutate` (`MUTATE_WORKERS` defaults to 1 locally; CI passes 4); survivors classified in `MUTATION.md` |
| Benchmarks | `internal/engine`, `scripts/bench.sh` | report-only, in `BENCHMARKS.md`, including group commit on/off and startup with/without hints |

**Shared helpers.** These live in `engine/helpers_test.go`:
- the `history` model, `writeDataFile(sync bool)`, `buildMultiSegment`, `snapshot`;
- `damages()`, with cases picked by violation name;
- `testOptions(limits)`;
- `reopen()`.

Subtle values that an expectation depends on are written at the call site.

**`reopen()` invariant checks** run after every recovery in every test (DD 3.4, "Додатково"):
1. KeyDir size equals the number of live keys in the log.
2. Every entry decodes with a valid CRC and the matching key.
3. No removed byte range contained a whole valid record (directory snapshots before and after `Open`).
4. Every data file's synced size equals its size (the test passes its `*simfs.SimFS`; no type assertion).
5. `Stats().ReadOnly` equals `!Store.Writable()`.
6. The file counters equal a recount from disk (`checkCounters`, DD 2.5).
7. Before `Open`, recovery's read-only replay runs twice on the same directory, using its trusted hints and ignoring them, and gives the same KeyDir, file counters and `liveBytes` (`checkReplayBothWays`, DD 3.4 property 7).

After the checks `reopen()` writes the hints of the segments `Open` queued, as the background writer would, so the test's next reopen loads them.

The checker decodes with its own limit-free reader, independent of the production scanner's options.

**CI:**
- build, vet, lint;
- `go test -race ./...`;
- the seeded packages again with a date-based seed, printed in the log;
- each fuzz target for 30 s;
- `make mutate`.

## 14. MVP boundaries

**In scope:** everything in sections 3–13, including hint files, group commit and incremental compaction (DD v1.3), and hint files for sealed segments (DD v1.4, DD 2.2.3).

**Out of scope (do not build):**
- TTL; key listing or scans;
- multi-key commands, atomic batches (`MSET`) and transactions;
- a hint file for the active segment;
- replication; on-disk checksums beyond the record and hint CRCs; compression;
- authentication or TLS; metrics endpoints;
- Windows support;
- a custom load generator (use `redis-benchmark`).

**Known limitations accepted:**
- Startup time is proportional to the data not covered by a trusted hint: the segment that is last in replay order, plus any sealed file whose hint is missing (not written yet) or rejected. Building KeyDir costs the same with or without hints, so with the data in the page cache hints save only about 10–15% (`BENCHMARKS.md`).
- With a trusted hint, damage inside its data file (a compaction output or a sealed segment) is found by `Get` (`ErrCorrupt`), not by `Open` (DD 2.4.6).
- `sync=always` throughput is bounded by the device's fsync latency, divided across each commit batch.
- A full merge temporarily needs free disk space equal to the live data, and transient RAM for the pending list (roughly 48 bytes plus key per live key); a step needs at most `CompactMaxBytes` (or one file's size) of each.
- A step whose window has no clean predecessors keeps the tombstones of current deletions (DD 2.5.2). They take disk space until a window with clean predecessors, or a full merge, covers them.
- Corruption that is not a torn tail stops the database from opening; there is no salvage mode.
- When `uint32` file IDs run out, the engine becomes read-only.

## 15. Decision log

| Decision | Rejected alternative | Reason |
| --- | --- | --- |
| Writer lock covers append **and** KeyDir update | separate locks | separate locks let the index and the log disagree on write order |
| Compaction output gets a fresh ID from the shared counter | reuse the highest input ID | reuse makes a `FileID` ambiguous while both files are open |
| The interval goes in the output's file name | a manifest file; the interval only in the hint | one rename makes the data and the supersession durable together; a manifest needs crash rules of its own; a hint is optional and not trusted without checks (DD 2.4.6) |
| In-place placement: an output takes its window's position in replay order | top placement: the output goes after every existing file | top placement would replay the window's records after newer files outside it, and an overwritten value would come back |
| Exact-match swap on `(FileID, ValueOffset)` | the condition `FileID < M` | a step does not roll, so the active segment's ID may be below `M`, and a Put made during the step would lose to the copy |
| Explicit `Type` byte | `ValSize = 0` as tombstone | empty values must be storable |
| Fail-stop on corruption that is not a torn tail | skip the bad record | lengths in a corrupt header cannot be trusted, so resync is guesswork |
| Torn tail = no whole valid record after the stop ("search" rule) | torn only if the file ends inside the record | tolerates zero-filled or garbage tails after a power loss; a false alarm refuses to start instead of losing data |
| Scan, classify, then change the disk | cut while scanning | a failed `Open` must leave the directory as it was |
| Readers check structure + CRC only; limits are write policy | persist limits in the directory and refuse lower ones | no reader can forget the limits, no extra file with its own crash rules; allocations are already bounded by file size |
| Sealing = fsync, then mark (one `Store` operation) | track a synced length per file | one rule with no exceptions; costs one fsync per file at `Open` |
| Read-only state owned by the store only | engine flag copied from the store | two flags drift apart on paths outside the append |
| One commit path with a leader-based queue for every policy | group commit only for `always` | the ordering rule, its hook and the precondition check exist in one place |
| Hint files for sealed files only (compaction outputs, and segments from DD v1.4), trusted only if they tile the file | a hint for the active segment; trust on CRC alone | a sealed file is never appended to and is fsynced before its hint is written; tiling catches stale and partial hints cheaply |
| Segment hints built from the segment's bytes by an owned background writer | build the hint from memory during appends; write it inside the roll | the hint then describes exactly what is on disk, and the commit path and roll stay as they are |
| A failed system call is `ErrIO`, its own error (DD v1.4) | the catch-all `ErrCorrupt` | "corrupt data" told users their data was damaged when nothing had been read |
| RESP2 subset + inline text | custom binary protocol | binary-safe, and `redis-cli`/`redis-benchmark` work unmodified |
| `KeyDir` keeps the DD's four fields (`Entry`) | store record offset/size | both are derivable; no change to the approved model |
| Retry on "file gone" in Get, then `ErrCorrupt` | hold a lock across lookup and read | keeps disk reads out of the index lock |
| Plain `int64` for every file position | a named type per position kind | the conversion lives in two helpers; a shared type would need a package that the import rules forbid |
