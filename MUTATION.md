# Mutation testing

Required by DD 3.5 (efficacy ≥ 90%, every survivor classified); set up in ARCHITECTURE §13.

**This file is the record of one run.** Its numbers and its survivor list describe the run below, measured on commit `36b51d77a16b7f72c41684c170e2e46295f7d266` (`main` after G13) for the pre-final self-review (G14, `SELF_REVIEW.md` part C). They are not kept up to date. After a change to the core packages, run `make mutate` again and redo the classification.

## Setup

| | |
| --- | --- |
| Tool | Gremlins v0.6.0 (`go install github.com/go-gremlins/gremlins/cmd/gremlins@v0.6.0`) |
| Command | `make mutate` = `gremlins unleash -i --workers $(MUTATE_WORKERS) --timeout-coefficient 40 -E 'internal/vfs/' -E 'cmd/' .` |
| Scope | everything under `internal/` except `vfs`: the core packages `storage`, `engine`, `compactor` and `index` (DD 3.5), plus `server`, which the same command picks up. `vfs` and `cmd` are excluded |
| Mode | `-i`: every mutant runs the whole suite, so engine tests can kill storage and compactor mutants |
| Workers | 1 by default (it heats a laptop); CI passes `MUTATE_WORKERS=4` |

Two traps with this version:
- Never pass `--test-cpu`: every run fails, so every mutant counts as killed.
- Keep the high timeout coefficient. The first coverage run comes from Go's test cache and is too fast to time from.

Gremlins also reports conditions inside `switch` cases, and constant declarations, as "not covered" even when tests run them (below).

## The run

The command above, with `--workers 2`, run on a clean export of the commit (`git archive`) on an Apple M1 Pro. The sabotage round of the same review was running at the same time. It took 3 h 29 min.

| Killed | Lived | Not covered | Timed out | Not viable | Test efficacy | Mutator coverage |
| --- | --- | --- | --- | --- | --- | --- |
| **617** | **41** | **66** | **56** | 0 | **93.77%** | 90.88% |

Efficacy is Killed / (Killed + Lived): 617 / 658. A timed-out mutant made the suite hang or loop (for example a server mutant that breaks `Shutdown`, or a classifier loop bound that never advances), so a test did catch it. Each one waits out 40× the suite time, which is most of the run's length.

Earlier recorded runs, for comparison:

| Run | Killed | Lived | Not covered | Timed out | Efficacy |
| --- | --- | --- | --- | --- | --- |
| G4, final | 280 | 19 | 20 | 15 | 93.65% |
| G8, final | 599 | 43 | 63 | 53 | 93.30% |
| **G14, this run** | **617** | **41** | **66** | **56** | **93.77%** |

Two G8 survivors were killed in this run:
- the open server gap, `server/server.go`, in `Shutdown`: `if err != nil` → `==` on waking a connection. **This kill depended on timing:** the verification run below let it live. The test has since been fixed (see "The verification run");
- `storage/compact.go`, `err != nil` → `==` on the close in the path that throws a failed hint away.

The segment hints of G11 (`storage/hint_file.go`, `engine/segment_hints.go`) left no survivor.

## Gaps this run found

Two "not covered" mutants in `engine/segment_hints.go` were real gaps. Both sit in the hint writer's `switch` in `writeSegmentHint`:
- `case err == nil:` negated, so a written hint logs "segment hint not written";
- `case ctx.Err() != nil:` negated, so a failed hint logs nothing, and a hint abandoned by `Close` logs a false warning.

Applied by hand, both survived the whole suite. The writer has no caller to return an error to, so its log line is the only report DD 2.2.3.4 asks for, and no test read it.

| Mutant | Test that now kills it (applied by hand: both fail) |
| --- | --- |
| `engine/segment_hints.go`, CONDITIONALS_NEGATION, `case err == nil:` | `TestSegmentHint_WriterLogsOnlyFailures` *(new)* |
| `engine/segment_hints.go`, CONDITIONALS_NEGATION, `case ctx.Err() != nil:` | `TestSegmentHint_WriterLogsOnlyFailures` *(new)*, `TestFault_SegmentHintWriter` (now checks the warning, or the read-only error for a failed fsync) |

## The verification run

G14's Verification Command ran `make mutate MUTATE_WORKERS=4` again, on the branch's working tree (the commit above plus G14's new tests), in 1 h 8 min:

| Killed | Lived | Not covered | Timed out | Not viable | Test efficacy | Mutator coverage |
| --- | --- | --- | --- | --- | --- | --- |
| 616 | 42 | 66 | 56 | 0 | 93.62% | 90.88% |

Compared with the recorded run:
- **One more survivor:** `server/server.go`, CONDITIONALS_NEGATION, `if err := c.SetReadDeadline(time.Unix(1, 0)); err != nil {` in `Shutdown`. This is G8's open gap. Applied by hand to a copy and run alone, `TestServer_ShutdownWaitsForRunningCommand` kills it in 10 of 10 runs. Under 4 workers it lived.
- **Why the kill depended on timing:** with the mutant, `Shutdown` closes each connection instead of waking it. The test waited only until `Serve` had returned, which happens when the listener closes, before `Shutdown` reaches its connection loop. It then released the blocked `SET` and expected `+OK`. If the `Shutdown` goroutine was descheduled in between, the `+OK` was written before the connection was closed, and the closed connection then looked like the expected end.
- **Fix (after this run):** a test-only hook, `Options.onWoken`, runs once `Shutdown` has woken every connection. The test releases the command only after it. The test passes 200 of 200 runs clean. With the mutant it fails 800 of 800 runs: eight copies at once, beside an engine test load.
- **Status: a real gap (G), now closed.** These counts are from the run before the fix. `make mutate` has not been re-run since.
- Two mutants swapped between "timed out" and "killed": `server/resp.go` NEGATION at line 82 timed out this time, and INCREMENT_DECREMENT at line 177 was killed. Both were caught in both runs.

## "Not covered" mutants

Apart from the two gaps above, all 64 are of two kinds. Each is keyed by file, mutation type and source text; a count in brackets is the number of mutants on that line.

**Conditions inside `switch` cases, which tests do run (31):**

| File | Source line | Run by |
| --- | --- | --- |
| `compactor/copy.go` | `case rec.Type == storage.TypePut:` | every merge test |
| `engine/compact.go` | `case err == nil && ran:`, `case err == nil, ctx.Err() != nil:` (×2) | every trigger test (`TestAutoCompact_*`) |
| `engine/errors.go` | `case err == nil:` (in `translateWrite`) | every write test; applied by hand in G4 and killed |
| `engine/recovery.go` | `case class == storage.Damaged:` | `TestRecover_CorruptLowerFileFailsOpen` and the damage tests |
| `server/commands.go` | `case err != nil:` (GET), `case err == nil:` (DEL) | every GET and DEL dispatch test |
| `server/commands.go` | `case code == codeIO:` (in `replyError`) | applied by hand in this review: `TestDispatch_EngineErrors` fails |
| `storage/hint.go` | `case e.Type == TypeDelete && e.ValueSize != 0:` (×2), `case len(e.Key) < MinKeySize:` (×2) | `TestHintWriter_RejectsInvalidEntries`, applied by hand in G8 |
| `storage/hint.go` | `case uint64(len(e.Key)) > math.MaxUint32:` (×2), `case w.count == math.MaxUint32:` | a key over 4 GiB or 2^32 entries; a test would need gigabytes (same as the `record.go` survivors below) |
| `storage/hint_read.go` | `case magic == hintMagicV1:`, `case magic != hintMagic:`, the header CRC case, `case string(trl[:hintMagicLen]) != hintEndMagic:`, the trailer CRC case, `case e.Type == TypeDelete && e.ValueSize != 0:` (×2) | one row each of `TestHint_TrustRules` |
| `storage/record.go` | `case keySize < MinKeySize:` (×2), `case t == TypeDelete && valueSize != 0:` (×2), `case have < size:` (×2), `case have > size:` (×2) | applied by hand in G4 and killed |

**Constant declarations (33):**
- **`iota + 1` in the unsigned enums:** `classify.go` (`TornTail`), `names.go` (`KindSegment`), `store.go` (`addActive`). Not viable, as found in G4.
- **The record header offsets** (`record.go`, `offTimestamp` … `offPayload`, and the compile-time size check, ×2). Not viable: the compile-time check fails the build.
- **The hint offsets** (`hint.go`, `hdrLo` … `trlCRC`, and its three compile-time checks; 19 mutants). Pinned byte for byte by `TestHint_GoldenV2` and the trust-rule rows.
- **Engine default:** `engine/options.go` `DefaultCompactInterval = 10 * time.Second`, asserted by `TestAutoCompact_Defaults` and `TestParseConfig_Defaults`.
- **Server defaults:** `server/server.go` `DefaultIdleTimeout`, `DefaultWriteTimeout` and `acceptBackoffMin`. The first is asserted by `TestParseConfig_Defaults`. The other two were not applied by hand.

## Survivors

**E** = equivalent: no input changes the observable result. **D** = defensible: the behaviour changes only in one of these ways:
- the amount of work;
- an allocation;
- a log line nobody else reads;
- an error's detail text;
- a case that cannot be built.

No survivor is a real gap. All 41 are the same mutants as in G8, with their source text unchanged. Their line numbers moved in two files, so the table keys them by text.

| # | File | Mutation | Source line | Class | Why |
| --- | --- | --- | --- | --- | --- |
| 1 | `engine/commit.go` | BOUNDARY `>` → `>=` | `if n > 0 && size+f > maxBatchBytes {` | D | Only a batch whose frames sum to exactly 4 MiB is split one request earlier. Every request still commits with the same result and fsync rules. |
| 2 | `engine/compact.go` | NEGATION `==` → `!=` | `"hint", res.HintErr == nil)` | D | The `hint` attribute of the "compaction finished" log line flips. Nothing else reads it. |
| 3 | `server/commands.go` | BOUNDARY `<=` → `<` | `if 'a' <= c && c <= 'z' {` | E | `z` is no longer upper-cased. No command name contains `Z`, and the unknown-command reply quotes the client's own bytes, so every reply is the same. |
| 4 | `server/resp.go` | BOUNDARY `<=` → `<` | `if n <= 0 {` (array length) | E | `*0` gives an empty slice instead of nil; `ReadRequest` skips both (`len(args) > 0`). |
| 5, 6 | `server/resp.go` | INVERT_NEGATIVES, ARITHMETIC_BASE | `buf = slices.Grow(buf, min(size-len(buf), len(buf)))` | D | The buffer grows by more than it needs; each read is still capped by `min(size, cap)`, so the same bytes are read. Only the allocation changes. |
| 7, 8 | `server/resp.go` | INVERT_NEGATIVES, ARITHMETIC_BASE | `errProtocol("argument length %d exceeds %d", end-start, …)` | D | Only the number in the error detail changes; the check on the line above is intact. |
| 9 | `server/server.go` | NEGATION | `if err := c.Close(); err != nil && !errors.Is(err, net.ErrClosed) {` | D | Only which close errors get a Debug log line. |
| 10 | `storage/classify.go` | BOUNDARY `<=` → `<` | `for start := stopOffset + 1; start+HeaderSize <= size; {` | E | The skipped position has exactly `HeaderSize` bytes left, and a valid record needs at least `HeaderSize + 1`. |
| 11 | `storage/classify.go` | BOUNDARY `<=` → `<` | `if n <= int64(len(win)) {` | E | A record that fills the window exactly is checked by the streamed CRC instead; both compute the same CRC. |
| 12 | `storage/hint.go` | ARITHMETIC_BASE | `buf := make([]byte, 0, HintHeaderSize+len(w.entries)+HintTrailerSize)` | D | Only the buffer's initial capacity changes; `append` grows it. |
| 13 | `storage/hint_read.go` | BOUNDARY `<` → `<=` | `if e.ValueOffset < 0 \|\| RecordOffset(e.ValueOffset, len(e.Key)) != next {` | E | A value offset of 0 cannot occur in a valid hint (a value starts at least `HeaderSize + 1` bytes in), and `RecordOffset(0, …)` is negative, so the second half of the same condition rejects it with the same rule. |
| 14, 15 | `storage/hint_read.go` | INVERT_NEGATIVES, ARITHMETIC_BASE | `if size > dataSize-next {` | D | A record overrunning the data file passes this entry's check, but the final check (the records must end exactly at the data file's size) rejects the same hint with the same rule, `hintTiling`. |
| 16, 17 | `storage/hint_read.go` | INVERT_NEGATIVES, ARITHMETIC_BASE | `if c.end-off < HintEntryHeaderSize {` | D | The "short entry" check stops firing. `window` never reads past the entries' end, so the stale bytes it returns then fail the key-length check, the entry CRC or tiling, and the hint is still rejected. `FuzzDecodeHint` runs the same inputs. |
| 18 | `storage/hint_read.go` | BOUNDARY `<` → `<=` | `if c.end-off < HintEntryHeaderSize {` | D | With exactly 29 bytes left, no valid entry fits (a key is at least 1 byte), so the hint is rejected either way; only the rule name can differ, for an entry that claims an empty key. |
| 19, 20 | `storage/hint_read.go` | INVERT_NEGATIVES, ARITHMETIC_BASE | `badHint(hintShortEntry, "%d bytes left at %d", c.end-off, off)` | D | Only the error detail's number. |
| 21, 22 | `storage/hint_read.go` | INVERT_NEGATIVES, ARITHMETIC_BASE | `badHint(hintShortEntry, "entry at %d needs %d bytes, %d left", off, n, c.end-off)` | D | Only the error detail's number. |
| 23–26 | `storage/hint_read.go` | NEGATION, BOUNDARY (×2), BOUNDARY | `if start := off - c.winOff; c.win != nil && start >= 0 && start+n <= int64(len(c.win)) {` | D | A buffered window is reused less often, so the reader reads again: same bytes, same results (as 33–34 in the scanner). |
| 27 | `storage/hint_read.go` | BOUNDARY `<` → `<=` | `if int64(cap(c.buf)) < want {` | D | The buffer is reallocated when it is exactly big enough. Only allocations change. |
| 28, 29 | `storage/record.go` | BOUNDARY `>` → `>=` (key, value) | `if keySize > math.MaxUint32 \|\| valueSize > math.MaxUint32 {` | D | Only a key or value of exactly 4 GiB − 1 bytes tells them apart. The engine's limits (DD 2.8) never allow one, and a test would need a 4 GiB buffer. |
| 30 | `storage/scanner.go` | BOUNDARY `<=` → `<` | `if o.ChunkSize <= 0 {` | D | `ChunkSize` 0 then reads each record with its own exact `ReadAt` instead of 64 KiB chunks. Records, offsets and errors are the same. |
| 31, 32 | `storage/scanner.go` | INVERT_NEGATIVES, ARITHMETIC_BASE | `if avail := s.size - off; avail < n {` | D | Without the early length check, `want` is still capped at the bytes left, the read comes back short, and the same violation is reported for the same record. Only the detail text changes and one read is added. |
| 33, 34 | `storage/scanner.go` | BOUNDARY (×2) | `if start := off - s.winOff; start >= 0 && start+n <= int64(len(s.win)) {` | D | A buffered window is reused less often, so the scanner reads again. Same bytes, same results. |
| 35, 36 | `storage/scanner.go` | INVERT_NEGATIVES, ARITHMETIC_BASE | `want := min(max(n, int64(s.opts.ChunkSize)), s.size-off)` | D | The read size stops being capped at the end of the file. `ReadAt` returns what exists (with `io.EOF`), which the code accepts. The buffer stays bounded by `max(n, chunk)`. |
| 37 | `storage/scanner.go` | BOUNDARY `<` → `<=` | `if int64(cap(s.buf)) < want {` | D | The buffer is reallocated when it is exactly big enough. Only allocations change. |
| 38 | `storage/segment.go` | BOUNDARY `<` → `<=` | `if size := s.size.Load(); off < 0 \|\| n < 0 \|\| off > size-n {` (`n < 0`) | E | `Store.ReadAt`, the only caller, already rejects every length outside 1..max. |
| 39 | `storage/store.go` | NEGATION `==` → `!=` | `if mode == addRoll && s.active != cur {` | E | In the `addActive` branch `s.active` is nil and `CreateActive` passes `cur == nil`, so `s.active != cur` is false either way. The check itself is an internal assertion that `writeMu` makes unreachable (ARCHITECTURE §6). |
| 40 | `storage/store.go` | BOUNDARY `>` → `>=` | `if other > id {` | E | `other == id` means the ID is already in the set, and the "already open" check above returns first. |
| 41 | `storage/store.go` | BOUNDARY `>` → `>=` | `if s.active != nil && id > s.active.name.ID {` | E | Same reason: a sealed file with the active segment's ID is a duplicate, refused by the "already open" check. |

Summary: 41 survivors, 0 real gaps, 9 equivalent, 32 defensible. The 2 real gaps this run found were among the "not covered" mutants and are closed (above).

## Re-running

```bash
make mutate                      # 1 worker; slow but cool
make mutate MUTATE_WORKERS=4     # as CI does
```

With 4 workers on an Apple-silicon laptop a full run takes 40–60 minutes; with 2 workers and other load, 3.5 hours. Most of that time goes to the timed-out mutants, each of which waits out 40× the suite time.
