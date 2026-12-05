# TinyCask Architecture

Technical blueprint for the product requirements in [docs/design-doc.md](docs/design-doc.md) (v1.2).

The design doc (**DD**) owns every behaviour rule, numbered `DD <section>.<item>` (e.g. `DD 2.4.4`). This file owns only the **how**: packages, types, steps, locks and file layouts. It cites the DD clause instead of restating a rule. If the two ever disagree, the DD wins and this file gets fixed. Code comments, tests and lint messages cite a DD clause or a section of this file (`ARCHITECTURE §6`), never an unnamed "invariant N".

- Module: `github.com/Maks9m/TinyCask` · Go 1.27 · stdlib only at runtime; `testify` and `rapid` in tests
- Platforms: macOS and Linux (no Windows)

---

## 1. System overview

TinyCask is a single-node Bitcask-style key-value store: every write is appended to a log file, and an in-memory hash map (KeyDir) points each live key at its newest record on disk. A read is one map lookup plus one `pread`. Writes pass through a commit queue whose leader appends a batch of records and, under `sync=always`, fsyncs them once. Compaction merges all sealed files into one output and writes a hint file next to it, so the next startup can rebuild KeyDir without reading that output.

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
internal/storage/        record codec, hint codec, file naming, segment, file set (Store), scanner, stop classifier
internal/compactor/      merge algorithm, hint writing
internal/engine/         façade, commit queue, recovery, durability, compaction scheduling, errors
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

Layout and trust rules: **DD 2.2.2** and **DD 2.4.6**. Implementation: `storage/hint.go` holds the codec.

- `HintWriter` appends one entry per copied record and writes the trailer in `Finish`. The compactor owns the file and its fsync, rename and `SyncDir` (§5.5).
- `ReadHint(f vfs.File, dataID uint32, dataSize int64, fn func(HintEntry) error) error` streams entries in bounded chunks and applies every trust check, including that the entries tile the data file exactly. Any failure returns an error wrapping `storage.ErrBadHint`; the caller falls back to a full scan.

### 3.3 Data directory

| File | Meaning |
| --- | --- |
| `seg_<id>.data` | Segment. The highest ID is the active segment. |
| `compact_<id>.data` | Compaction output. Supersedes every data file with a lower ID (DD 2.4.2). |
| `compact_<id>.tmp` | Unfinished compaction. Deleted at startup. |
| `compact_<id>.hint` | Hint file of `compact_<id>.data`. |
| `compact_<id>.hint.tmp` | Unfinished hint. Deleted at startup. |
| `LOCK` | Exclusive advisory lock held for the engine's lifetime. |

`<id>` is a `uint32` rendered as 10 zero-padded decimal digits. IDs only grow; gaps are normal. Name handling: DD 2.1 (Storage items 4–5). `storage.ParseFileName` has three outcomes: a TinyCask file, not a TinyCask file (ignored), malformed (`ErrBadFileName`).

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
| hint file | hint-файл | `compact_<id>.hint` | — |
| commit batch | пакет | the requests one commit-queue leader processes together | — |
| torn tail | обірваний хвіст | an early stop classified as torn by DD 2.4.4 | any other damage |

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
- KeyDir operations: `Get`, `Put` (returns the previous entry), `Delete` (returns the previous entry), `Len`, `UpdateIf(key, cond, new)`, and `UpdateIfBatch(items, cond)`, which applies up to 1024 conditional swaps under one `Lock()` for the compactor (DD 2.5.5). KeyDir owns its `RWMutex` and never does I/O.
- Engine counters (atomics): `liveBytes` = total size of the records KeyDir points at; `diskBytes` = total size of all data files (hint files excluded). Garbage ratio = `1 - liveBytes/diskBytes`.
- One helper, `applyLocked(key, newEntry|tombstone)`, updates KeyDir and `liveBytes` together. Every writer of KeyDir goes through it: the commit leader, replay, hint loading and the compaction swap.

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
2. `Store.ReadAt(FileID, RecordOffset, RecordSize)`: one `pread` of the whole record.
3. `storage.Decode` (structure + CRC) and compare the stored key → return a copy of the value. Any failure → `ErrCorrupt`.
4. `storage.ErrFileNotFound` (a compaction dropped the file between steps 1 and 2) → go to step 1. After the third attempt → `ErrCorrupt`.

Get never takes the writer lock.

### 5.3 Delete — DD 2.3.1

Delete is a commit-path request (§5.1) with a tombstone frame. Its precondition is checked by the leader under the writer lock; the hook `afterDeleteCheck` runs between the check and the append.

### 5.4 Open (recovery) — DD 2.4

`engine/recovery.go`. Nothing on disk changes before step 5.

1. `MkdirAll(dir)`; if it created the directory, `SyncDir(parent)`. Take `LOCK` (held → `ErrLocked`).
2. `List` → `planRecovery`: parse names (malformed → `ErrCorrupt` wrapping `storage.ErrBadFileName`), mark for removal every `*.tmp`, every data file and hint superseded by the highest `compact_<M>.data`, and every hint without its data file. The rest is the replay list, in ascending ID order.
3. For each file in the replay list:
   - `compact_<M>.data` with a `compact_<M>.hint`: `storage.ReadHint`; on success feed every entry to `applyLocked` and skip the scan. On `ErrBadHint`, log a warning, mark the hint for removal and scan instead. (The `ignoreHints` test option forces the scan.)
   - Otherwise scan from offset 0 with `storage.Scanner` (no limits, §3.1): PUT → `applyLocked(entry)`, tombstone → `applyLocked(tombstone)`.
   - On an early stop: `storage.ClassifyStop(f, stopOffset, size)` returns `TornTail` or `Damaged`. It is a pure function over the file's bytes: it searches every offset after the stop for a whole valid record, reading in bounded chunks. `TornTail` is accepted only for the last file in the list and only if it is a `seg_` file (DD 2.4.4); it is recorded as a pending cut. Anything else fails `Open` with `ErrCorrupt` naming the file and offset.
4. Compute `liveBytes` as part of `applyLocked`.
5. Apply (DD 2.4.5): remove the marked files; truncate the pending cut and `Sync` it; `Store.Register(name)` for every replayed file (open, `Sync`, mark sealed: §6); `SyncDir`.
6. `Store.CreateActive(nextID)` (one above every ID seen, or 1), `SyncDir`, set `diskBytes`.
7. Start the background goroutines (fsync ticker, compaction trigger).

Startup always creates a fresh active segment and never appends to a file from a previous run. Every error leaving `Open` is translated (§8).

### 5.5 Compaction — DD 2.5

Engine side (`engine/compact.go`, single-flight: a second request returns `ErrCompactionRunning`):

1. Under the writer lock: roll the active segment `A` (§5.6), reserve `M = A+1`, create the new active segment `A+2`. Inputs = `Store.SealedIDs()`, all `< M`.

Compactor side (`compactor.Run`), no writer lock held:

2. Create `compact_<M>.tmp`. Scan inputs in ascending ID order (no limits). A PUT record is live iff `KeyDir.Get(key)` equals exactly this record's `(FileID, ValueOffset)`. Copy live records with one `Write` each, add an entry to the `HintWriter`, and remember `(key, new Entry)` in the pending list. Tombstones and dead records are skipped. Test hook `afterCopy`.
3. `Sync` the output, `Rename` to `compact_<M>.data`, `SyncDir`. From this instant the output is authoritative on disk.
4. Write `compact_<M>.hint.tmp` from the `HintWriter`, `Sync`, `Rename` to `compact_<M>.hint`, `SyncDir`. A non-sync failure here removes the `.hint.tmp` and continues without a hint (DD 2.5.4).
5. `Store.Register` the output as sealed file `M`.
6. Swap the index with `KeyDir.UpdateIfBatch` in batches of ≤ 1024 keys, condition `entry.FileID < M` (DD 2.5.5). Test hook `afterSwap`.
7. `Store.Drop(inputs)` (after this, readers holding an old entry get `ErrFileNotFound` and retry), delete the input files and their hints, `SyncDir`. Recompute `diskBytes`.

Failure handling (DD 2.5.7): a failed `Sync`/`SyncDir` anywhere makes the store refuse writes, which makes the engine read-only (§6). Any other error or a context cancellation before step 3 deletes the `.tmp` and leaves everything as it was.

Why it is safe (rules in DD 2.5, "safety invariants"):
- The output's ID is higher than every input and lower than every segment written during or after the merge, so replay order equals write order.
- Compaction always merges **all** sealed files, so dropping tombstones cannot resurrect a key from a file that was left out.
- The output is fsynced before the rename, because after the rename the inputs may be deleted.
- A hint is trusted only if it tiles the data file exactly, so a stale or partial hint is never used.

Trigger: a ticker (default 10 s) starts a compaction when garbage ratio ≥ 0.5 and `diskBytes` ≥ 16 MiB; the `COMPACT` command starts one unconditionally and waits for it.

### 5.6 Roll

`Store.Roll(nextID)`:
1. Seal the active segment (`Sync`, then mark sealed).
2. `Create` the next segment.
3. `SyncDir`.

If no next ID exists (`uint32` exhausted), `Roll` returns `storage.ErrIDsExhausted` and marks the store as refusing writes (DD 2.1, Storage item 7).

### 5.7 Close

1. Cancel the background context and wait for the goroutines. An in-flight compaction aborts and removes its `.tmp`.
2. Drain the commit queue: queued requests get `ErrClosed`.
3. Under the writer lock: `Sync` the active segment, close all files, release `LOCK`.

Later calls return `ErrClosed`, and `Close` is idempotent. A `Get` that races `Close` returns its value or `ErrClosed`: `Store.ReadAt` is safe concurrently with `Store.Close`.

## 6. Concurrency model

| Lock | Owner | Protects | Held during I/O? |
| --- | --- | --- | --- |
| `queueMu` `sync.Mutex` | `engine` | the commit queue slice and leader hand-off | never |
| writer `sync.Mutex` | `engine` | a commit batch (appends + sync + matching KeyDir updates), roll, compaction start | yes (append, batch sync) |
| `KeyDir.mu` `sync.RWMutex` | `index` | the map | **never** |
| `Store.mu` `sync.RWMutex` | `storage` | the file set (ID → open file) | read lock: yes, for the `pread`; write lock: only for map changes |
| `Store.writeMu` `sync.Mutex` | `storage` | the single-writer contract of the active-file calls `Append`/`CreateActive`/`Roll`. `Register` and `Drop` are not under it: the compactor calls them without the writer lock (§5.5), and they never touch the active file, only sealed files and the file map (under `Store.mu`) | yes |

- **Lock order: writer → KeyDir → Store.** Never acquire in the reverse direction. Never call into the engine while holding `KeyDir.mu`. `queueMu` is a leaf: held only to push or pop, never while taking another lock.
- `Store.writeMu` is taken with `TryLock`: if a second caller overlaps, the call returns `storage.ErrConcurrentWrite` instead of silently handing out duplicate offsets. The engine's writer lock means this never happens in correct code; tests prove the guard fires.
- **Read-only has one owner:** the store's `damaged` flag. The engine has no flag of its own: `writableLocked()` and `Stats().ReadOnly` both read `Store.Writable()`, so `INFO` can never report a writable engine whose store refuses writes. Every path that can damage the store (failed truncate, failed sync of a file or directory, IDs exhausted) sets the flag inside `storage`.
- **Sealed ⇒ synced:** `Store` has one sealing operation, "`Sync`, then mark sealed", used by `Roll` and `Register`. No other code sets the flag.
- The interval fsync grabs the active file under the writer lock, releases it, then calls `Sync` outside the lock so writers are not stalled.
- Files are closed only after they are removed from the Store under its write lock, which guarantees no read is in flight on them.
- **Test hooks:** unexported no-op function fields in the engine's `Options` (`afterAppend`, `afterDeleteCheck`, `afterLookup`, `afterTick`, `afterCopy`, `afterSwap`), so the engine's public API exposes none. The compactor receives `afterCopy`/`afterSwap` as the exported fields `AfterCopy`/`AfterSwap` of `compactor.Job`, because the engine lives in another package and could not set unexported ones; `compactor.Job` is internal, so they never reach a caller of `engine`. Each marks one point where another goroutine may interleave, and one deterministic test per hook pauses there.
- Goroutines: accept loop, one per connection, fsync ticker (`sync=interval` only), compaction ticker, a running compaction. Every one is tied to a `context.Context` and a `sync.WaitGroup`; `Close`/shutdown waits for all of them. No goroutine outlives its owner.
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
| compaction output, hint | §5.5 steps 3–4 |
| directory after create/rename/delete | `Store.syncDir` after each namespace change; `Open` syncs the parent of a new data directory |
| Close | §5.7 |

Appends are one unbuffered `Write` per record, so an acknowledged write always survives a process crash. An fsync error is never retried: the store is marked damaged and the engine becomes read-only.

## 8. Error handling

- Engine sentinels: `ErrKeyNotFound`, `ErrInvalidKey`, `ErrKeyTooLarge`, `ErrValueTooLarge`, `ErrNoSpace`, `ErrReadOnly`, `ErrClosed`, `ErrCorrupt`, `ErrLocked`, `ErrCompactionRunning` (DD 2.3.3.4). The one exception: a `Compact` stopped by the caller's context returns that context's error, wrapped; one stopped by `Close` returns `ErrClosed` (`engine/compact.go`, `compactError`).
- Lower-layer sentinels: `vfs.ErrNoSpace`, `vfs.ErrLocked`, `storage.ErrCorrupt`, `storage.ErrBadFileName`, `storage.ErrBadHint`, `storage.ErrFileNotFound`, `storage.ErrStoreDamaged`, `storage.ErrIDsExhausted`, `storage.ErrConcurrentWrite`, `storage.ErrStoreClosed`.
- **Translation at the boundary** (`engine/errors.go`) happens in two stages:
  1. If the store refuses writes after the call, the error is `ErrReadOnly` wrapping the cause, whatever the cause was (DD 2.3.3.3). This check is structural, so no table order can make "no space" win.
  2. Otherwise one table maps the cause:

     | Lower-layer error | Engine error |
     | --- | --- |
     | `storage.ErrStoreClosed` | `ErrClosed` |
     | `vfs.ErrNoSpace` | `ErrNoSpace` |
     | `vfs.ErrLocked` | `ErrLocked` |
     | `storage.ErrCorrupt`, `ErrBadFileName`, `ErrFileNotFound` (after Get's last retry) | `ErrCorrupt` |
     | any other lower-layer error (for example a plain I/O error of a rolled-back write or a read) | `ErrCorrupt` |

  An error that already is an engine error passes through unchanged. The last row is the catch-all of DD 2.3.3.4: no lower-layer error leaves the engine on its own. The original error stays in the chain (`fmt.Errorf("%w: %w", ...)`).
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
| `ErrInvalidKey`, `ErrKeyTooLarge`, `ErrValueTooLarge`, wrong argument count | `invalid_argument` |
| `ErrCorrupt` | `corrupt` |
| `ErrCompactionRunning` | `busy` |
| unknown command (including `CONFIG`) | `unknown_command` |
| anything else | `internal` (details go to the log, not the client) |

- **Parsing:** a request is either a RESP2 array of bulk strings or one inline line split on runs of spaces and tabs (no quotes). Command names are case-insensitive.
- **Parser limits:** inline line ≤ 64 KiB; ≤ 8 array elements; bulk length ≤ max value size. Limits are checked before allocating. A framing violation gets `-ERR protocol ...` and only that connection is closed.
- **Pipelining:** replies are buffered and flushed when the read buffer is empty.

**Server behaviour:**
- At most `MaxConns` connections; extra ones are closed immediately.
- Idle read deadline 5 min; write deadline 10 s.
- On SIGINT/SIGTERM: stop accepting, let in-flight commands finish (up to 5 s), then `engine.Close()`.

## 10. Engine API

```go
func Open(fsys vfs.FS, dir string, opts Options) (*Engine, error)
func (e *Engine) Put(key, value []byte) error
func (e *Engine) Get(key []byte) ([]byte, error)
func (e *Engine) Delete(key []byte) error
func (e *Engine) Compact(ctx context.Context) error
func (e *Engine) Stats() Stats   // Keys, Segments, DataFiles, LiveBytes, DiskBytes, GarbageRatio, ReadOnly, Compactions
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
| `-compact-ratio` | `0.5` | garbage ratio that triggers a merge |
| `-compact-min-bytes` | `16MiB` | no automatic merge below this size |
| `-compact-interval` | `10s` | how often the trigger is evaluated (`0` disables) |
| `-max-conns` | `1024` | connection limit |

Invalid or contradictory values produce a usage error before the data directory is touched. Tests shrink the size options (for example 4 KiB segments) to exercise rolls and merges quickly.

## 13. Testing architecture

The test plan and the properties are in DD 3; the rule-to-test table is DD 3.6.

| Kind | Where | Notes |
| --- | --- | --- |
| Unit | each package | codec round-trip, golden bytes (record and hint), KeyDir under `-race` with shared keys, parser tables |
| Conformance | `internal/vfs` | `vfstest` for `OSFS` (`t.TempDir()`) and `SimFS` |
| Integration | `internal/engine` | engine + storage + compactor on `SimFS` and on `OSFS` |
| Fault injection | `internal/engine`, `internal/storage` | DD 3.3 scenarios 1–6 through the single `SimFS` injector; every fault point is reached |
| Hook tests | `internal/engine`, `internal/compactor` | one deterministic interleaving per hook (§6) |
| Property-based | `internal/engine`, `internal/storage`, `internal/index` | DD 3.4 properties 1–8 with `pgregory.net/rapid`; failing cases saved under `testdata/rapid/` and replayed |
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

The checker decodes with its own limit-free reader, independent of the production scanner's options.

**CI:**
- build, vet, lint;
- `go test -race ./...`;
- the seeded packages again with a date-based seed, printed in the log;
- each fuzz target for 30 s;
- `make mutate`.

## 14. MVP boundaries

**In scope:** everything in sections 3–13, including hint files and group commit.

**Out of scope (do not build):**
- TTL; key listing or scans;
- multi-key commands, atomic batches (`MSET`) and transactions;
- incremental compaction; hint files for regular segments;
- replication; on-disk checksums beyond the record and hint CRCs; compression;
- authentication or TLS; metrics endpoints;
- Windows support;
- a custom load generator (use `redis-benchmark`).

**Known limitations accepted:**
- Startup time is proportional to the data not covered by a trusted hint (every segment, plus any compaction output whose hint is missing or rejected).
- With a trusted hint, damage inside a compaction output is found by `Get` (`ErrCorrupt`), not by `Open` (DD 2.4.6).
- `sync=always` throughput is bounded by the device's fsync latency, divided across each commit batch.
- Compaction temporarily needs free disk space equal to the live data, and transient RAM for the pending list (roughly 32 bytes plus key per live key).
- Corruption that is not a torn tail stops the database from opening; there is no salvage mode.
- When `uint32` file IDs run out, the engine becomes read-only.

## 15. Decision log

| Decision | Rejected alternative | Reason |
| --- | --- | --- |
| Writer lock covers append **and** KeyDir update | separate locks | separate locks let the index and the log disagree on write order |
| Compaction output gets a reserved ID between inputs and new writes | reuse the highest input ID | reuse makes a `FileID` ambiguous while both files are open |
| Output supersedes all lower IDs | manifest file | one filename rule gives crash-safe cleanup with no extra file |
| Explicit `Type` byte | `ValSize = 0` as tombstone | empty values must be storable |
| Fail-stop on corruption that is not a torn tail | skip the bad record | lengths in a corrupt header cannot be trusted, so resync is guesswork |
| Torn tail = no whole valid record after the stop ("search" rule) | torn only if the file ends inside the record | tolerates zero-filled or garbage tails after a power loss; a false alarm refuses to start instead of losing data |
| Scan, classify, then change the disk | cut while scanning | a failed `Open` must leave the directory as it was |
| Readers check structure + CRC only; limits are write policy | persist limits in the directory and refuse lower ones | no reader can forget the limits, no extra file with its own crash rules; allocations are already bounded by file size |
| Sealing = fsync, then mark (one `Store` operation) | track a synced length per file | one rule with no exceptions; costs one fsync per file at `Open` |
| Read-only state owned by the store only | engine flag copied from the store | two flags drift apart on paths outside the append |
| One commit path with a leader-based queue for every policy | group commit only for `always` | the ordering rule, its hook and the precondition check exist in one place |
| Hint files only for compaction outputs, trusted only if they tile the file | hints for every segment; trust on CRC alone | outputs are sealed (never appended to) and fsynced before rename; tiling catches stale and partial hints cheaply |
| RESP2 subset + inline text | custom binary protocol | binary-safe, and `redis-cli`/`redis-benchmark` work unmodified |
| `KeyDir` keeps the DD's four fields (`Entry`) | store record offset/size | both are derivable; no change to the approved model |
| Retry on "file gone" in Get, then `ErrCorrupt` | hold a lock across lookup and read | keeps disk reads out of the index lock |
| Plain `int64` for every file position | a named type per position kind | the conversion lives in two helpers; a shared type would need a package that the import rules forbid |
