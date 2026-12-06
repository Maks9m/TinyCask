# Mutation testing

Required by DD 3.5 (efficacy ≥ 90%, every survivor classified); set up in ARCHITECTURE §13. First recorded for group G4 on 2026-12-05; this version is group G8's, recorded on 2026-12-06.

## Setup

| | |
| --- | --- |
| Tool | Gremlins v0.6.0 (`go install github.com/go-gremlins/gremlins/cmd/gremlins@v0.6.0`) |
| Command | `make mutate` = `gremlins unleash -i --workers $(MUTATE_WORKERS) --timeout-coefficient 40 -E 'internal/vfs/' -E 'cmd/' .` |
| Scope | everything under `internal/` except `vfs`: the core packages `storage`, `engine`, `compactor` and `index` (DD 3.5), plus `server`, which the same command picks up. `vfs` and `cmd` are excluded |
| Mode | `-i`: every mutant runs the whole suite, so engine tests can kill storage and compactor mutants |
| Workers | 1 by default (it heats a laptop); CI and the runs below use `MUTATE_WORKERS=4` |

Two traps with this version: never pass `--test-cpu` (every run fails and every mutant counts as killed), and keep the high timeout coefficient (the first coverage run comes from Go's test cache and is too fast to time from). Gremlins also reports conditions inside `switch` cases, and constant declarations, as "not covered" even when tests run them (below).

## Results

| Run | Killed | Lived | Not covered | Timed out | Not viable | Test efficacy | Mutator coverage |
| --- | --- | --- | --- | --- | --- | --- | --- |
| G4, before its gap tests | 272 | 29 | 20 | 13 | 0 | 90.37% | 93.77% |
| G4, final | 280 | 19 | 20 | 15 | 0 | 93.65% | 93.73% |
| G8, first run (compactor and server now have code) | 592 | 49 | 65 | 52 | 0 | 92.36% | 90.79% |
| **G8, final** (this commit) | **599** | **43** | **63** | **53** | 0 | **93.30%** | 91.06% |

Efficacy is Killed / (Killed + Lived). A timed-out mutant made the suite hang or loop (for example a server mutant that breaks `Shutdown`, or a classifier loop bound that never advances), so a test did catch it. Each one waits out 40× the suite time, which is most of the run's length.

## "Not covered" mutants

All 63 are of two kinds:

- **30 conditions inside `switch` cases**, which tests do run:
  - `compactor/copy.go:43`, `engine/compact.go:212`, `:214` (×2), `engine/recovery.go:138`, `server/commands.go:133`, `:144`: on every merge, trigger check, recovery and command test;
  - `engine/errors.go:69` and `storage/record.go:59`, `:61`, `:167`, `:169` (×2 each): applied by hand in G4 and killed;
  - `storage/hint_read.go:136`, `:138`, `:140`, `:159`, `:161`, `:240` (×2): one row each of `TestHint_TrustRules` (v1 magic, header magic, header CRC, trailer magic, trailer CRC, tombstone with a value);
  - `storage/hint.go:93` (×2), `:95` (×2): `TestHintWriter_RejectsInvalidEntries`, added in G8. `:93:14` and `:95:18` were applied by hand and the test fails on each;
  - `storage/hint.go:97` (×2), `:99`: a key over 4 GiB or 2^32 entries; the test would need gigabytes (same as survivors 30–31).
- **33 constant declarations**:
  - `iota + 1` in the unsigned enums (`classify.go:18`, `names.go:15`, `store.go:401`) and the record header offsets `record.go:29–33`, `:37` (×2): not viable, as found in G4 (the offsets are guarded by a compile-time check);
  - the hint offsets `hint.go:40–54`, `:59–61` (19 mutants): pinned byte for byte by `TestHint_GoldenV2` and the trust-rule rows;
  - `engine/options.go:29` (`DefaultCompactInterval`): asserted by `TestAutoCompact_Defaults`;
  - `server/server.go:21`, `:23`, `:29` (server defaults): not applied by hand.

Apart from the hand checks named above, these were mapped to the tests that exercise them, not re-applied one by one.

## Real gaps found, and the tests that close them

### G4

The first G4 run had 29 survivors. Ten were real gaps; each got a test, and each mutant was re-applied by hand to confirm the test kills it.

| Mutant | What was untested | Test |
| --- | --- | --- |
| `engine/commit.go:89` `n > 0` → `n >= 0` | one frame above the 4 MiB batch cap must still commit | `TestCommit_GroupFrameAboveByteCapStillCommits` |
| `engine/commit.go:128` `damage == nil` → `!=` | a request that landed before a failed truncate must carry the damage as its cause | new assertion in `TestCommit_GroupFailedTruncateFailsEveryWaiter` |
| `engine/recovery.go:256` (×2) | the torn-tail warning's `dropped_bytes` value | new assertion in `TestRecover_TornTailInHighestFileIsTruncated` |
| `storage/classify.go:62` `p <= last` → `<` | a valid record exactly at the last offset of a window | `TestClassifyStop_FindsRecordAtWindowEdge` |
| `storage/classify.go:109` (×2) | the streamed CRC must stop at the record's end | `TestClassifyStop_FindsRecordAtWindowEdge` |
| `storage/classify.go:92` (×2) | a header claiming bytes past the end of the file is not a record | `TestClassifyStop_HeaderClaimingBytesPastEOFIsTorn` |
| `storage/store.go` `discard`: `err != nil` → `==` | a failed delete of a refused segment must be reported | `TestFault_StoreCreateActive_DiscardRemoveFails` |

### G8

The first G8 run had 49 survivors. Twelve mutants were real gaps (nine killed by Gremlins in the final run, the hint writer's two by hand, plus one server gap left open, survivor 10). The final run confirms each test below kills its mutants (`resp.go:149` now hangs, so it times out).

| Mutant | What was untested | Test |
| --- | --- | --- |
| `compactor/compactor.go:213` `start < len` → `<=` | exactly 1024 swaps take one batch, with no empty batch after it | `TestCompactor_SwapsExactlyOneFullBatch` |
| `engine/compact.go:233` (×2) `>=` → `>` | the trigger holds at exactly `CompactMinBytes` and exactly `CompactRatio` | `TestAutoCompact_DueAtExactThresholds` |
| `engine/ids.go:17` `>` → `>=` | `math.MaxUint32` itself is a usable file ID | `TestCompactStep_UsesTheLastFileID` |
| `engine/options.go:109` `<= 1` → `< 1` | `CompactRatio` may be exactly 1 | `TestOpen_AcceptsRatioOne` |
| `storage/hint_read.go:220` `c.end-off` → `+` | an entry whose key runs one byte past the entries is a short entry, caught before any CRC | `TestHint_TrustRules`, row "key one byte past the entries" |
| `storage/hint.go:93`, `:95` (not covered) | `HintWriter.Add` refuses a tombstone with a value and an empty key | `TestHintWriter_RejectsInvalidEntries` |
| `server/resp.go:149` `==` → `!=` | a bulk longer than the 64 KiB read chunk (the buffer must grow) | `TestReadRequest_BulkLargerThanChunk` |
| `server/resp.go:230` `len(b) > 0` → `>= 0` | `*\r\n`, an empty array length, is a protocol error and not a panic | `TestReadRequest_ProtocolErrors`, row "empty array length" |
| `server/resp.go:329` `c > '~'` → `>=` | error details keep `~` | `TestPrintable_KeepsOnlyPrintableASCII` |

## Survivors of the final run

Line numbers are those of the final run. **E** = equivalent (no input changes the observable result), **D** = defensible (the behaviour changes only in the amount of work, an allocation, a log line or an error's detail text, or a case that cannot be built), **G** = a real gap left open, with the reason.

| # | Mutant | Class | Why |
| --- | --- | --- | --- |
| 1 | `engine/commit.go:89:22` `size+f > maxBatchBytes` → `>=` | D | Only a batch whose frames sum to exactly 4 MiB is split one request earlier. Every request still commits with the same result and fsync rules. |
| 2 | `engine/compact.go:95:87` `res.HintErr == nil` → `!=` | D | The `hint` attribute of the "compaction finished" log line flips. Nothing else reads it. |
| 3 | `server/commands.go:103:20` `c <= 'z'` → `<` | E | `z` is no longer upper-cased. No command name contains `Z`, and the unknown-command reply quotes the client's own bytes, so every reply is the same. |
| 4 | `server/resp.go:112:7` `n <= 0` → `< 0` | E | `*0` gives an empty slice instead of nil; `ReadRequest` skips both (`len(args) > 0`). |
| 5, 6 | `server/resp.go:150:35` `size-len(buf)` → `+` (two operators) | D | The buffer grows by more than it needs; each read is still capped by `min(size, cap)`, so the same bytes are read. Only the allocation changes. |
| 7, 8 | `server/resp.go:190:65` `end-start` → `+` (two operators) | D | Only the number in the "argument length" error detail changes; the check on line 189 is intact. |
| 9 | `server/server.go:210:27` `!errors.Is(err, net.ErrClosed)` negated | D | Only which close errors get a Debug log line. |
| 10 | `server/server.go:241:53` `err != nil` → `==` | G | When waking a connection succeeds, `Shutdown` closes it instead. No test has a command in flight during `Shutdown`, so a reply cut short goes unnoticed. `server` is outside DD 3.5's core packages; left for G10's review. |
| 11 | `storage/classify.go:54:48` `start+HeaderSize <= size` → `<` | E | The skipped position has exactly `HeaderSize` bytes left, and a valid record needs at least `HeaderSize + 1`. |
| 12 | `storage/classify.go:95:7` `n <= len(win)` → `<` | E | A record that fills the window exactly is checked by the streamed CRC instead; both compute the same CRC. |
| 13 | `storage/compact.go:271:28` `err != nil` → `==` | D | On the path that throws a failed hint away, a successful close adds an empty-cause error to an error that is already returned. Only its text changes. |
| 14 | `storage/hint.go:122:54` capacity sum `+` → `-` | D | Only the buffer's initial capacity changes; `append` grows it. |
| 15 | `storage/hint_read.go:171:19` `ValueOffset < 0` → `<= 0` | E | A value offset of 0 cannot occur in a valid hint (a value starts at least `HeaderSize + 1` bytes in), and `RecordOffset(0, …)` is negative, so the second half of the same condition rejects it with the same rule. |
| 16, 17 | `storage/hint_read.go:175:20` `dataSize-next` → `+` (two operators) | D | A record overrunning the data file passes this entry's check, but the final check (the records must end exactly at the data file's size) rejects the same hint with the same rule, `hintTiling`. |
| 18, 19 | `storage/hint_read.go:207:10` `c.end-off` → `+` (two operators) | D | The "short entry" check stops firing. `window` never reads past the entries' end, so the stale bytes it returns then fail the key-length check, the entry CRC or tiling, and the hint is still rejected. `FuzzDecodeHint` runs the same inputs. |
| 20 | `storage/hint_read.go:207:15` `< HintEntryHeaderSize` → `<=` | D | With exactly 29 bytes left, no valid entry fits (a key is at least 1 byte), so the hint is rejected either way; only the rule name can differ, for an entry that claims an empty key. |
| 21, 22 | `storage/hint_read.go:208:78` `c.end-off` → `+` | D | Only the error detail's number. |
| 23, 24 | `storage/hint_read.go:221:102` `c.end-off` → `+` | D | Only the error detail's number. |
| 25–28 | `storage/hint_read.go:248:36`, `:52` (×2), `:68` (window reuse bounds) | D | A buffered window is reused less often, so the reader reads again: same bytes, same results (as survivors 34–35 in the scanner). |
| 29 | `storage/hint_read.go:252:23` `cap(c.buf) < want` → `<=` | D | The buffer is reallocated when it is exactly big enough. Only allocations change. |
| 30, 31 | `storage/record.go:118:13` and `:43` `> math.MaxUint32` → `>=` | D | Only a key or value of exactly 4 GiB − 1 bytes tells them apart. The engine's limits (DD 2.8) never allow one, and a test would need a 4 GiB buffer. |
| 32, 33 | `storage/scanner.go:147:21` `s.size - off` → `+` (two operators) | D | Without the early length check, `want` is still capped at the bytes left, the read comes back short, and the same violation is reported for the same record. Only the detail text changes and one read is added. |
| 34, 35 | `storage/scanner.go:150:36` and `:52` (window reuse bounds) | D | A buffered window is reused less often, so the scanner reads again. Same bytes, same results. |
| 36, 37 | `storage/scanner.go:154:53` `s.size-off` → `+` (two operators) | D | The read size stops being capped at the end of the file. `ReadAt` returns what exists (with `io.EOF`), which the code accepts. The buffer stays bounded by `max(n, chunk)`. |
| 38 | `storage/scanner.go:155:23` `cap(s.buf) < want` → `<=` | D | The buffer is reallocated when it is exactly big enough. Only allocations change. |
| 39 | `storage/scanner.go:21:17` `ChunkSize <= 0` → `< 0` | D | `ChunkSize` 0 then reads each record with its own exact `ReadAt` instead of 64 KiB chunks. Records, offsets and errors are the same. |
| 40 | `storage/segment.go:86:41` `n < 0` → `n <= 0` | E | `Store.ReadAt`, the only caller, already rejects every length outside 1..max. |
| 41 | `storage/store.go:487:11` `mode == addRoll` → `!=` | E | In the `addActive` branch `s.active` is nil and `CreateActive` passes `cur == nil`, so `s.active != cur` is false either way. The check itself is an internal assertion that `writeMu` makes unreachable (ARCHITECTURE §6). |
| 42 | `storage/store.go:491:13` `other > id` → `>=` | E | `other == id` means the ID is already in the set, and the "already open" check above returns first. |
| 43 | `storage/store.go:496:28` `id > s.active.name.ID` → `>=` | E | Same reason: a sealed file with the active segment's ID is a duplicate, refused by the "already open" check. |

Summary: 1 real gap left open (non-core, #10), 9 equivalent, 33 defensible.

## Re-running

```bash
make mutate                      # 1 worker; slow but cool
make mutate MUTATE_WORKERS=4     # as CI does
```

With 4 workers on an Apple-silicon laptop the G8 runs took 38 and 61 minutes, depending on what else was running. Most of that time goes to the timed-out mutants, each of which waits out 40× the suite time. After any change to the core packages, re-run, and classify each new survivor here.
