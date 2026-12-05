# Mutation testing

Required by DD 3.5 (efficacy ≥ 90%, every survivor classified); set up in ARCHITECTURE §13. Recorded for group G4 on 2026-12-05.

## Setup

| | |
| --- | --- |
| Tool | Gremlins v0.6.0 (`go install github.com/go-gremlins/gremlins/cmd/gremlins@v0.6.0`) |
| Command | `make mutate` = `gremlins unleash -i --workers $(MUTATE_WORKERS) --timeout-coefficient 40 -E 'internal/vfs/' -E 'cmd/' .` |
| Scope | the core packages `internal/storage`, `internal/engine`, `internal/index` (`compactor` and `server` hold no code yet; `vfs` and `cmd` are excluded) |
| Mode | `-i`: every mutant runs the whole suite, so engine tests can kill storage mutants |
| Workers | 1 by default (it heats a laptop); CI and the run below use `MUTATE_WORKERS=4` |

Two traps with this version: never pass `--test-cpu` (every run fails and every mutant counts as killed), and keep the high timeout coefficient (the first coverage run comes from Go's test cache and is too fast to time from). Gremlins also reports conditions inside `switch` cases as "not covered" although tests run them, so those are checked by hand (below).

## Results

| Run | Killed | Lived | Not covered | Timed out | Not viable | Test efficacy | Mutator coverage |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Before the G4 gap tests | 272 | 29 | 20 | 13 | 0 | 90.37% | 93.77% |
| **Final** (this commit) | **280** | **19** | **20** | **15** | 0 | **93.65%** | 93.73% |

Efficacy is Killed / (Killed + Lived). A timed-out mutant made the suite loop forever (for example a classifier loop bound that never advances), so a test did catch it. The 20 "not covered" mutants were each applied by hand and the suite run:

- **9 not viable** (do not compile): `iota + 1` → `iota - 1` in the unsigned enums (`classify.go:18`, `names.go:15`, `store.go:370`), and the header offsets `record.go:29–33` and `:37`, which the compile-time check `[1]struct{}{}[offPayload-HeaderSize]` rejects.
- **11 killed**: `errors.go:69`, `recovery.go:186`, `record.go:59` (×2), `record.go:61` (×2), `record.go:167` (×2), `record.go:169` (×2).

So no mutant is uncovered in fact, and the efficacy over every mutant that compiles is (280 + 15 + 11) / (280 + 15 + 11 + 19) = 94.2%.

## Real gaps found, and the tests that close them

The first run had 29 survivors. Ten were real gaps; each now has a test, and each mutant was re-applied by hand to confirm the test kills it.

| Mutant | What was untested | Test |
| --- | --- | --- |
| `engine/commit.go:89` `n > 0` → `n >= 0` | one frame above the 4 MiB batch cap must still commit (a batch takes at least one request) | `TestCommit_GroupFrameAboveByteCapStillCommits` |
| `engine/commit.go:128` `damage == nil` → `!=` | a request that landed before a failed truncate must carry the damage as its cause | new assertion in `TestCommit_GroupFailedTruncateFailsEveryWaiter` |
| `engine/recovery.go:256` (×2) | the torn-tail warning's `dropped_bytes` value | new assertion in `TestRecover_TornTailInHighestFileIsTruncated` |
| `storage/classify.go:62` `p <= last` → `<` | a valid record exactly at the last offset of a window | `TestClassifyStop_FindsRecordAtWindowEdge` |
| `storage/classify.go:109` (×2) | the streamed CRC must stop at the record's end, not read the bytes after it | `TestClassifyStop_FindsRecordAtWindowEdge` |
| `storage/classify.go:92` (×2) | a well-formed header claiming bytes past the end of the file is not a record | `TestClassifyStop_HeaderClaimingBytesPastEOFIsTorn` |
| `storage/store.go` `discard`: `err != nil` → `==` | a failed delete of a refused segment must be reported | `TestFault_StoreCreateActive_DiscardRemoveFails` |

## Survivors of the final run

Line numbers are those of the final run. **E** = equivalent (no input changes the observable result), **D** = defensible (the behaviour changes only in the amount of work or a case that cannot be built).

| # | Mutant | Class | Why |
| --- | --- | --- | --- |
| 1 | `engine/commit.go:89:22` `size+f > maxBatchBytes` → `>=` | D | Only a batch whose frames sum to exactly 4 MiB is split one request earlier. Every request still commits with the same result and fsync rules; only the grouping changes. |
| 2 | `engine/recovery.go:101:66` `name.ID > compactID` → `>=` | E | Two `compact_<M>.data` files with the same ID cannot exist in one directory, so equal IDs never meet. |
| 3 | `engine/recovery.go:107:16` `len(files) > 0` → `>= 0` | E | With no files, the branch computes `maxID + 1 = 0 + 1`, which is `firstSegmentID`, the value it already had. |
| 4 | `storage/classify.go:54:48` `start+HeaderSize <= size` → `<` | E | The skipped position has exactly `HeaderSize` bytes left, and a valid record needs at least `HeaderSize + 1` (a non-empty key, DD 2.2.1), so no record can start there. |
| 5 | `storage/classify.go:95:7` `n <= len(win)` → `<` | E | A record that fills the window exactly is checked by the streamed CRC instead of the in-window CRC; both compute the same CRC over the same bytes. |
| 6, 7 | `storage/record.go:118:13` and `:43` `> math.MaxUint32` → `>=` | D | Only a key or value of exactly 4 GiB − 1 bytes tells them apart. The engine's limits (DD 2.8) never allow one, and a test would need a 4 GiB buffer. |
| 8 | `storage/scanner.go:21:17` `ChunkSize <= 0` → `< 0` | D | `ChunkSize` 0 then reads each record with its own exact `ReadAt` instead of 64 KiB chunks. Records, offsets and errors are the same; only the number of reads changes. |
| 9, 10 | `storage/scanner.go:147:21` `s.size - off` → `+` (two operators) | D | Without the early length check, `want` is still capped at the bytes left, the read comes back short, and line 168 reports the same violation for the same record. Only the error's detail text changes and one read is added. Allocation stays bounded by the cap. |
| 11, 12 | `storage/scanner.go:150:36` and `:52` (window reuse bounds) | D | A buffered window is reused less often, so the scanner reads again. Same bytes, same results. |
| 13, 14 | `storage/scanner.go:154:53` `s.size-off` → `+` (two operators) | D | The read size stops being capped at the end of the file. `ReadAt` returns what exists (with `io.EOF`), which the code accepts, so the result is the same. The buffer is still bounded by `max(n, chunk)`, and `n` was already checked against the file. |
| 15 | `storage/scanner.go:155:23` `cap(s.buf) < want` → `<=` | D | The buffer is reallocated when it is exactly big enough. Only allocations change. |
| 16 | `storage/segment.go:86:41` `n < 0` → `n <= 0` | E | `Store.ReadAt`, the only caller, already rejects every length outside 1..max, so `n == 0` never reaches here. The inner check only asserts the internal rule. |
| 17 | `storage/store.go:444:11` `mode == addRoll` → `!=` | E | In the `addActive` branch, line 439 has already returned unless `s.active` is nil, and `CreateActive` passes `cur == nil`, so `s.active != cur` is false either way. The check itself is an internal assertion: only overlapping `Roll` calls could fire it, and `writeMu` refuses those (ARCHITECTURE §6). |
| 18 | `storage/store.go:448:13` `other > id` → `>=` | E | `other == id` means the ID is already in the set, and the "already open" check above returns first. |
| 19 | `storage/store.go:453:28` `id > s.active.name.ID` → `>=` | E | Same reason: a sealed file with the active segment's ID is a duplicate, refused by the "already open" check. |

Summary: 0 real gaps left, 9 equivalent, 10 defensible.

## Re-running

```bash
make mutate                      # 1 worker; slow but cool
make mutate MUTATE_WORKERS=4     # as CI does
```

A full run with 4 workers took 7 to 13 minutes on an Apple-silicon laptop, depending on what else was running. Most of that time goes to the timed-out mutants, each of which waits out 40× the suite time. After any change to the core packages, re-run, and classify each new survivor here.
