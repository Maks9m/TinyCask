# TinyCask Roadmap

One developer, part-time. Implementation is done by Claude Opus 5.5 (high effort) in Claude Code, **one ticket group per session**. The hours below are *your* time (prompting, reviewing the diff, running the verification), not model time.

Restructured on 2026-12-05 after the midterm review (`MIDTERM_FEEDBACK.md`, decisions in `MIDTERM_PLAN.md`). The requirements are `docs/design-doc.md` (v1.3; G10 makes it v1.4); the implementation plan is `ARCHITECTURE.md`. Weeks 1–2 are done and kept below as history.

**Extended on 2026-12-11 after the early-final review** (`EARLY_FINAL_FEEDBACK.md`, graded commit `96adeb5`, before G8 and G9). Re-checked on `main` at `bdb2ff7` by running the report's tests (Appendix C) and replaying its sabotage diffs (Appendix B):
- **Already fixed by G8:** bug 6 (a merge dropped a durable value before its replacement was synced). Properties 1, 4 and 8, the benchmarks, the README and the 3.6 table are done too.
- **Still open:** bug 4 (H4: no `-compact-max-bytes` / idle-timeout flag), bug 5 (H5, H5b: a failed system call is reported as `ErrCorrupt`), sabotages 37, 39, 41 and 45 not caught, 28 caught by a property only in some runs, 21 and 48 only by properties, 40 only as a hang. Core LOC is 2,940 by the DD 4.4 command and about 2,866 by the Professor's count (requirement ≥ 3,000).
- **Decisions (user, 2026-12-11):** add both missing flags and restore "every parameter has a flag" (DD 2.8); add an 11th engine error `ErrIO` with its own server reply (DD 2.3.3.4); reach ≥ 3,000 core lines with a fourth scope extension, **hint files for sealed segments** (DD v1.4, never padding); the Redis byte-for-byte comparison test skips when `redis-server` is missing and CI installs Redis 8.12 so it always runs there.
- The old G10 (self-review) is now **G14**. The final grading reruns the whole process with fresh sabotages, so G14 is not optional.

## How to use this file

1. Pick the next unchecked group whose dependencies are done. Merge the previous group's pull request and update your local `main` first (`git switch main && git pull`).
2. Start a fresh Claude Code session and say: **"Implement group G3 from ROADMAP.md."** `CLAUDE.md` tells Opus to read the group and the DD clauses and ARCHITECTURE sections it names.
   - **Branch first.** Before any other change, Opus checks that the current branch is `main` and the working tree is clean, then runs `git switch -c <branch>` with the name in the group's **Branch** line. If it is not on `main`, the tree is dirty, or the branch already exists, it stops and asks you.
   - **"Continue group G3 from part C"** means stay on the group's existing branch; Opus only checks that it is checked out.
3. Opus works through the group's parts in order, runs `make check` as it goes, and closes the group **once**:
   - `fault-test-writer`, only if the group touches disk code;
   - then `invariant-reviewer`;
   - then `dod-verifier`.

   Small fixes between parts do not get their own review chain.
4. When Opus reports done, run the group's **Verification Command** yourself, skim the diff, then commit (`G3: single commit path with group commit`), push the branch and open a pull request into `main`.
5. Clear the session before the next group.

**Sizing.** A group is one area of the code, about 600–1,200 changed lines (production + tests), with one Verification Command. That is what one high-effort session handles well without the context degrading.

**When to split.** Each group lists its parts (A, B, C…) in a safe order. If a group is not green after one session, or the session's context is getting heavy, commit the finished parts (the user commits), clear, and start the next session with **"Continue group G3 from part C."**

## Plan at a glance

| Group | Theme | Replaces | Your hours | Demo at the end |
| --- | --- | --- | --- | --- |
| G1 | Recovery correctness | midterm H1, H2, H3 | 3 | Damage mid-file refuses to open; smaller limits lose nothing |
| G2 | Simulator crash model, one fault injector | midterm §7 | 2.5 | Crash → restart → power loss loses nothing |
| G3 | Commit path, group commit, concurrency, errors | midterm D, F, S12/15/16/18 | 3.5 | Same-key races are deterministic tests; `always` shares fsyncs |
| G4 | Names, references, tooling, first properties | midterm E, §5, §8, §11 | 2.5 | `make mutate` ≥ 90%, fuzzers in CI |
| G5 | Compactor | T3.1, T3.2 | 3.5 | Space reclaimed; crash at every merge step is safe |
| G6 | Hint files, auto trigger, core-size checkpoint | T3.3 + extension | 3 | Fast startup from hints; LOC counted |
| G6b | Incremental compaction (third extension) | DD v1.3 | 5 | Bounded steps reclaim garbage without rewriting cold files; core ≥ 3,000 |
| G7 | RESP server and binary | T3.4, T3.5, T3.6 | 3.5 | `redis-cli` and `redis-benchmark` work |
| G8 | Proof: model and properties, coverage, fuzz | T4.1, T4.4 | 3 | Property 1 with both crash kinds passes 2,000 iterations |
| G9 | Benchmarks, report, release | T4.2, T4.3, T4.5 | 3 | `BENCHMARKS.md`, README, tag `v0.1.0` |
| G10 | DD v1.4, bugs 4 and 5 | early-final bugs 4, 5, cluster H, "Decisions to write down" | 3 | Flags accepted; a disk error never says "corrupt data" |
| G11 | Hint files for sealed segments (fourth extension) | early-final core-size finding | 4 | `Open` scans only the active segment; core ≥ 3,000 by both counts |
| G12 | Deterministic tests for missed sabotages and negative scenarios | early-final §9, §12, §13, §14 | 3.5 | Sabotages 21, 28, 37, 39, 40, 41, 45, 48 each caught every run |
| G13 | Reference and end-to-end tests, test quality | early-final §7, §9, §10, §11, §16 | 3.5 | Redis comparison in CI; the binary is built and run by a test |
| G14 | Pre-final self-review (was G10) | midterm priority 5, early-final §17 | 3 | Own sabotage round, matrix, mutation survivors and combinations reviewed |

Total: about 52 hours. Critical path: G1 → G2 → G3 → G5 → G6 → G6b → G8 → G9 → G10 → G11 → G12 → G13 → G14. G4 can run any time after G3, and G7 any time after G5. G12 and G13 may swap.

**Before G1 (5 minutes, by hand):**
- `brew install cloc`;
- `go install github.com/go-gremlins/gremlins/cmd/gremlins@v0.6.0`.

---

## Completed: weeks 1–2 (history)

These tickets were done against DD v1.1. Where their criteria differ from DD v1.2 (for example, T2.3's "a torn or corrupt tail in the highest-ID file is truncated"), **DD v1.2 and the groups below win**.

- [x] **T1.1** Repository scaffolding: `go.mod`, `Makefile`, `.golangci.yml`, CI, `cmd/tinycask -version`.
- [x] **T1.2** VFS interfaces, `OSFS`, conformance suite `vfstest`.
- [x] **T1.3** Record codec v1, golden test, `FuzzDecodeRecord`.
- [x] **T1.4** KeyDir index with `UpdateIf` and memory benchmark.
- [x] **T1.5** Segments and the file set (`Store`).
- [x] **T1.6** Chunked segment scanner.
- [x] **T2.1** SimFS core.
- [x] **T2.2** Engine open/put/get/delete/close, stats.
- [x] **T2.3** Recovery and the invariant checker.
- [x] **T2.4** SimFS fault injection.
- [x] **T2.5** Write-failure handling, sync policies, scenarios 1 and 3.

---

## G1 — Recovery correctness (3 h)
- [x] Done
- **Branch:** `fix/recovery-correctness`
- **Goal:** Recovery decides from the bytes, never loses an acknowledged record and never trusts a file it did not fsync. Fixes midterm bugs H1, H2, H3 and sabotage 13.
- **Read first:** DD 2.2.1, 2.4, 2.7.2, 2.8.2, 3.3 (scenarios 5–6), 3.4 ("Додатково"); ARCHITECTURE §3.1, §5.4, §6 (sealing), §13 (shared helpers, `reopen()` checks).
- **Files/Packages Touched:** `internal/storage/` (`record.go`, `errors.go`, `scanner.go`, `segment.go`, `store.go`, new `classify.go`, tests); `internal/engine/` (`recovery.go`, `engine.go`, `options.go`, `errors.go`, `recovery_test.go`, `invariants_test.go`, `helpers_test.go`, `engine_test.go`).
- **Dependencies:** none.
- **Parts and Acceptance Criteria:**
  - **A. Structure-only reading (DD 2.2.1, 2.8.2):**
    - `Decode`, the scanner and `Store.ReadAt` take no limits and check only the structure rules plus the CRC.
    - `Encode` checks structure only. `Put` checks `MaxKeySize`/`MaxValueSize`. `Get` and `Delete` reject only an empty key.
    - `storage.Limits` no longer reaches any reader (remove the type if nothing else needs it).
    - No allocation exceeds the bytes remaining in the file.
    - Storage tests that asserted "key/value over limit" on the read side now assert the structural rule that fires instead. Their allocation checks stay. The golden test is unchanged.
  - **B. Stop classifier (DD 2.4.4):**
    - `storage.ClassifyStop(f, stopOffset, size)` is a pure function that reads in bounded chunks and returns `TornTail` or `Damaged`.
    - A table test with exact answers covers: a cut inside the header; a cut inside the value; a zero-filled tail; a garbage tail; a flipped value byte followed by an intact record; a flipped length field followed by an intact record.
  - **C. Recovery order and fail-stop (DD 2.4):**
    - Recovery scans and classifies every file before changing anything.
    - A torn tail is cut only in the last file and only if it is a `seg_` file. Every other early stop fails `Open` with `ErrCorrupt` naming the file and offset, and the directory is byte-identical afterwards.
    - `TestRecover_CorruptRecordInsideHighestFileDropsTheRest` expected bug H1. Replace it with a test that expects `ErrCorrupt` and cites DD 2.4.4 (scenario 5).
    - A malformed data-file name fails `Open` with `engine.ErrCorrupt` wrapping `storage.ErrBadFileName` (DD 2.1).
    - `Open` syncs the parent directory after creating the data directory (DD 2.4.1).
  - **D. Sealed ⇒ synced (DD 2.4.5, 2.7.2):**
    - `Store` has one sealing operation, "`Sync`, then mark sealed", used by `Roll` and `Register`. `openSegment` no longer sets the flag.
    - Every replayed file is fsynced before `Open` returns.
    - Basic scenario 4: `sync=interval`, `Put`, crash before a tick, restart, `Close`, `Restart(LoseUnsynced)` → the key survives.
  - **E. Oracles and fixtures (DD 3.4):**
    - Move the shared fixtures into `helpers_test.go`.
    - `writeDataFile` takes `sync bool`, and `testOptions` takes the limits.
    - `damages()` picks cases by violation name and covers every rule a scan can meet, including an empty key and a tombstone with a value.
    - `checkInvariants` decodes with its own limit-free reader.
    - `reopen()` additionally checks ARCHITECTURE §13 items 3 (no removed range held a whole valid record) and 4 (synced size equals size; pass the test's `*simfs.SimFS`, no type assertion).
    - `TestOpen_Defaults` compares against literal DD values (64 MiB, 1 KiB, 1 MiB).
  - **F. Limits on reopen (scenario 6):**
    - `TestReopen_LoweredLimits` and `TestReopen_RaisedLimits` go through `reopen()`, with values on both sides of the limit and small records after them.
    - Nothing acknowledged is lost, and new `Put`s obey the new limits.
- **Verification Command:** `make check && go test -race -count=20 -run 'Classify|Recover|Reopen|Invariant' ./internal/storage/ ./internal/engine/`

## G2 — Simulator crash model and one fault injector (2.5 h)
- [x] Done
- **Branch:** `feature/simfs-crash-model`
- **Goal:** The simulator can produce every failure DD 3.3 lists, one injector reaches every fault point, and crash tests chain a second failure.
- **Read first:** DD 3.3, 3.5 (fault points); ARCHITECTURE §11, §13.
- **Files/Packages Touched:** `internal/vfs/` (`vfs.go` doc comments), `internal/vfs/simfs/` (`faults.go`, `simfs.go`, `file.go`, tests), `internal/vfs/vfstest/`, test files in `internal/storage/` and `internal/engine/` (porting off the private `faultFS` doubles).
- **Dependencies:** G1.
- **Parts and Acceptance Criteria:**
  - **A. VFS contract:** the `FS`/`File` doc comments state the four promises of ARCHITECTURE §11. Both implementations pass the conformance suite, extended with a test per promise that both can show.
  - **B. One fault injector:**
    - `FailNth(op, n, err)` with an optional skip count can fail every FS and File method listed in ARCHITECTURE §11. It fires once and can be disarmed.
    - The engine and storage `faultFS` doubles are deleted and their tests ported.
  - **C. Crash model:**
    - `Restart(KeepAll)`, `Restart(LoseUnsynced)` and `Restart(KeepUnsyncedPrefix(rng))`.
    - Directory operations stay pending until `SyncDir`, and a power-loss restart undoes the pending ones.
    - An operation log records namespace changes and syncs, in order.
    - Each mode has its own unit test.
  - **D. Chained failures:**
    - Full scenario 4 (`TestCrash_RestartThenPowerLoss`) with both loss modes.
    - Split `TestCrash_PartialWrite` into a process-crash test and a power-loss test that keeps part of the torn record, so the power-loss half can fail if recovery keeps the tail.
  - **E. Every fault point in `Open`:**
    - A loop fails each FS call that `Open` makes, one at a time (k = 1, 2, … until `Open` succeeds).
    - After each failure the directory is unchanged and the next `Open` succeeds.
    - The final message lists any error block in `Open`/recovery that is still unreached, with the reason.
- **Verification Command:** `make check && go test -race -count=1 ./internal/vfs/... && go test -race -count=10 -run 'TestCrash_|TestFault_|Open' ./internal/storage/ ./internal/engine/`

## G3 — Commit path, group commit, concurrency and errors (3.5 h)
- [x] Done
- **Branch:** `feature/group-commit`
- **Goal:** One commit path owns the ordering rule and group commit, the interleavings that matter are deterministic tests, the read-only state has one owner, and every error leaving the engine is translated. Part of the scope extension (group commit).
- **Read first:** DD 2.3 (all), 2.6, 2.7, 2.8.3; ARCHITECTURE §4 (`applyLocked`), §5.1–5.3, §5.6–5.7, §6, §8, §10.
- **Files/Packages Touched:** `internal/engine/` (new `commit.go`, `engine.go`, `errors.go`, `options.go`, `stats.go`, `sync.go`, tests); `internal/storage/` (`store.go`, `errors.go`, tests); `internal/index/` (tests only).
- **Dependencies:** G2.
- **Parts and Acceptance Criteria:**
  - **A. Commit path (DD 2.3.1):**
    - `Put` and `Delete` go through a leader-based queue: batch cap 128 requests or 4 MiB; under `always`, one `SyncActive` per batch; KeyDir is applied after the sync.
    - `applyLocked` is the only writer of KeyDir and `liveBytes`, and replay uses it too.
    - Failure tests per DD 2.3.1.7: a failed write in the middle of a batch; a failed truncate; a failed shared fsync, after which every waiter gets `ErrReadOnly` and KeyDir is unchanged.
    - Fsyncs per batch are asserted from the SimFS operation log.
  - **B. Hooks (ARCHITECTURE §6):** `afterAppend`, `afterDeleteCheck` and `afterLookup`, each with a deterministic test:
    - two `Put`s of one key end with `Get` equal to the log, before and after reopen (catches sabotage 12);
    - two `Delete`s of one key: exactly one succeeds and exactly one tombstone exists (sabotage 18);
    - a file dropped between `Get`'s lookup and read is retried, and after three failures the result is `ErrCorrupt`.
  - **C. One read-only owner:**
    - The engine's `readOnly` flag is gone; `writableLocked` and `Stats().ReadOnly` read `Store.Writable()`.
    - A `Drop` whose `SyncDir` fails makes `Stats().ReadOnly` true at once.
    - `reopen()` and every fault test check ARCHITECTURE §13 item 5.
  - **D. Store guard:** `Store.writeMu` taken with `TryLock`. Overlapping calls return `storage.ErrConcurrentWrite` (test with 8 goroutines calling `Append` directly). The `Store` doc says `ReadAt` is safe concurrently with `Close`.
  - **E. Errors (DD 2.3.3, ARCHITECTURE §8):**
    - Two-stage translation.
    - A table test (operation × injected lower-layer failure → engine error), including "no space plus a failed truncate → `ErrReadOnly`" (sabotage 16).
    - A precedence test.
    - IDs exhausted → read-only (`CreateActive` near `math.MaxUint32`).
    - Every exported engine method's doc comment lists its errors.
  - **F. Remaining scenarios:**
    - A flipped byte in a stored value → `Get` returns `ErrCorrupt` (sabotage 15).
    - A torn tombstone keeps the old value after restart.
    - `Close` racing `Get`/`Put`: every call returns its normal result or `ErrClosed`.
    - `SyncInterval` with a policy other than `interval` is rejected (DD 2.8.3).
    - `Stats` gains `Segments` and `DataFiles`.
    - A KeyDir test where writers share keys and are checked against a model.
- **Verification Command:** `make check && go test -race -count=20 -run 'Commit|Group|Hook|SameKey|Translate|ReadOnly|Close' ./internal/storage/ ./internal/index/ ./internal/engine/`

## G4 — Names, references, tooling, first properties (2.5 h)
- [x] Done
- **Branch:** `refactor/names-and-tooling`
- **Goal:** The code speaks the glossary, every comment cites a real clause, and mutation testing, fuzzing and property-based tests run in the workflow.
- **Read first:** ARCHITECTURE §3.4, §13; DD 3.4, 3.5.
- **Files/Packages Touched:** every package under `internal/` (renames and comments); `.golangci.yml`; `Makefile` (`mutate`, `fuzz`); `.github/workflows/ci.yml`; `go.mod`/`go.sum` (`pgregory.net/rapid`, test-only); `internal/storage/` and `internal/engine/` tests; new `MUTATION.md`.
- **Dependencies:** G3.
- **Parts and Acceptance Criteria:**
  - **A. Renames:**
    - `ErrSegmentNotFound` → `ErrFileNotFound`, `ErrSegmentDamaged` → `ErrStoreDamaged`, `CommandIndex` → `Entry`.
    - `storage.Header` and `DecodeHeader` are unexported.
    - No comment says "immutable", "inactive" or "read-only handle".
  - **B. References:**
    - `grep -rn 'invariant [0-9]' internal .golangci.yml` finds nothing.
    - Every replaced comment cites a DD clause or ARCHITECTURE section that exists.
    - The `depguard` messages are updated.
  - **C. Test readability:**
    - The five `Register` refusals become a named table test.
    - `TestEngine_EndToEndOnOSFS` is split by behaviour.
    - `TestSync_AlwaysOnOSFS` and `TestKeyDir_EmptyKeyIsDistinct` are renamed or reshaped so their names say what they check.
    - `TestScanner_Corruption`'s limits are declared next to it.
  - **D. Properties and fuzzing:**
    - DD 3.4 properties 2, 3, 5 and 6 are written with `rapid`; failing cases are saved under `testdata/rapid/`.
    - `FuzzScanLog` is added.
    - `make fuzz` runs every fuzz target that exists, and the corpus lives in `testdata/fuzz/`.
  - **E. Mutation testing:**
    - `make mutate` runs the ARCHITECTURE §13 recipe.
    - `MUTATION.md` records the run (tool, command, killed/lived/not covered) and classifies every survivor as a real gap, equivalent or defensible. Real gaps get a test.
    - Efficacy on storage/index/engine is ≥ 90%.
  - **F. CI:**
    - a job that reruns the seeded packages with a date-based seed and prints it;
    - each fuzz target for 30 s;
    - a `make mutate` job.
- **Verification Command:** `make check && make fuzz && make mutate && ! grep -rn 'invariant [0-9]' internal .golangci.yml`

## G5 — Compactor (3.5 h)
- [x] Done
- **Branch:** `feature/compactor`
- **Goal:** DD 2.5 end to end (without the hint file), callable as `Engine.Compact`, crash-safe at every step and race-free with `Get`. Replaces T3.1 and T3.2.
- **Read first:** DD 2.3.2.5, 2.5, 2.7.3, 3.3 (scenario 2); ARCHITECTURE §4 (`UpdateIfBatch`), §5.5, §6.
- **Files/Packages Touched:** `internal/compactor/` (`compactor.go`, tests); `internal/engine/` (`compact.go`, tests); `internal/index/` (`UpdateIfBatch`, tests); `internal/storage/` (`SealedIDs`, temp-file helpers, tests).
- **Dependencies:** G3.
- **Parts and Acceptance Criteria:**
  - **A. Merge:**
    - `Engine.Compact` rolls, reserves `M` and creates the active segment `M+1` under the writer lock, then merges without it.
    - Afterwards the directory holds exactly `compact_<M>.data` and the newer segments, disk usage drops, every key reads back, and deleted keys stay deleted after reopen.
    - Liveness uses exact `(FileID, ValueOffset)` equality. The swap uses `UpdateIfBatch` with ≤ 1024 keys per lock.
  - **B. Order and durability:**
    - The step order of ARCHITECTURE §5.5 is asserted from the SimFS operation log: fsync before rename, `SyncDir` after rename and after the deletes.
    - A failed sync or `SyncDir` makes the engine read-only. Any other failure (write error, no space, cancellation) removes the `.tmp` and leaves the engine writable (DD 2.5.7).
  - **C. Concurrency:**
    - Hooks `afterCopy` and `afterSwap` get deterministic tests: a `Put` and a `Delete` during the merge must win.
    - A stress test runs writers, deleters and readers during repeated merges; the final state equals a model before and after reopen, under `-race`.
    - A second `Compact` returns `ErrCompactionRunning`.
  - **D. Scenario 2 and crash sweep:** for every write, sync, rename and remove of one merge, crash at that point:
    - as a process crash;
    - as a power loss;
    - as a power loss after a completed restart.

    Each case is compared with the model, includes deleted keys (resurrection check) and runs `reopen()`.
  - **E. Cancellation:** cancelling the context, or `Engine.Close`, stops a merge promptly and removes its `.tmp`.
- **Verification Command:** `make check && go test -race -count=1 -run 'Compact|InterruptedCompaction|GetDuringCompact' ./internal/index/ ./internal/compactor/ ./internal/engine/`

## G6 — Hint files, automatic trigger, core-size checkpoint (3 h)
- [x] Done
- **Branch:** `feature/hint-files`
- **Goal:** Startup reads hints instead of compaction outputs, with a safe fallback; compaction starts by itself; and we know whether the core reaches 3,000 lines. Part of the scope extension (hint files); replaces T3.3.
- **Read first:** DD 2.2.2, 2.4.6, 2.5.4, 2.8, 3.4 (property 7), 4.4; ARCHITECTURE §3.2, §5.4 step 3, §5.5 steps 2 and 4, §12.
- **Files/Packages Touched:** `internal/storage/` (new `hint.go`, `names.go`, tests, `FuzzDecodeHint`); `internal/compactor/` (hint writing); `internal/engine/` (`recovery.go` hint path, `compact.go` trigger, `options.go`, `stats.go`, tests).
- **Dependencies:** G5.
- **Parts and Acceptance Criteria:**
  - **A. Codec:** `HintWriter` and `ReadHint` per ARCHITECTURE §3.2. A golden test pins the bytes.
  - **B. Trust rules:** a table test with one row per trust rule of DD 2.4.6 shows that breaking it rejects the hint, falls back to a full scan and produces the same KeyDir.
  - **C. Hint writing and loading:**
    - The compactor writes the hint per DD 2.5.4; a non-sync failure leaves the merge complete without a hint.
    - Recovery loads trusted hints and removes rejected or orphaned ones.
    - The crash sweep from G5 is extended to every step of hint writing.
  - **D. Property 7:** the KeyDir built from hints equals the one built by a full scan (option `ignoreHints`) on random histories with compactions. `FuzzDecodeHint` is added.
  - **E. Automatic trigger (old T3.3):**
    - It evaluates `1 - liveBytes/diskBytes ≥ CompactRatio && diskBytes ≥ CompactMinBytes` every `CompactInterval`, with `0` disabling it.
    - The ticker is driven by an injectable channel.
    - Tests: no merge below the threshold, one above it, no overlap.
    - A failed merge is logged and retried later. It makes the engine read-only only if a sync failed (DD 2.5.7).
    - `Stats` gains the completed-compaction count. `Close` waits for the goroutine.
  - **F. Core-size checkpoint (DD 4.4):**
    - Count the core with the DD 4.4 command (the Professor's rule: no `engine/options.go`, `engine/errors.go` or `doc.go`; it gave 1,374 at the midterm). Report the count and project G7–G9 (the server and benchmarks add no core lines).
    - If the projection is below 3,000, **stop and ask the user** to pick a third extension (candidates: incremental compaction, `MSET` batches, TTL). It then gets its own group G6b, and the DD needs an update.
- **Verification Command:** `make check && go test -race -count=1 -run 'Hint|AutoCompact|Stats' ./internal/storage/ ./internal/compactor/ ./internal/engine/ && go test -run '^$' -fuzz FuzzDecodeHint -fuzztime 30s ./internal/storage/ && cloc --quiet --include-lang=Go --fullpath --not-match-f='(_test\.go|/doc\.go|internal/engine/(options|errors)\.go)$' internal/storage internal/index internal/engine internal/compactor`

## G6b — Incremental compaction, the third extension (5 h, two sessions)
- [x] Done
- **Branch:** `feature/incremental-compaction`
- **Goal:** DD v1.3. Compaction runs in bounded steps, each over a window of adjacent sealed files chosen by reclaimable bytes. An output takes its window's place in replay order and is named by its interval (`compact_<Lo>_<Hi>_<ID>.data`). Hint files move to v2 (entry `Type`, interval in the header). This takes the core past 3,000 lines (DD 4.4).
- **Read first:** DD 2.1 (KeyDir note; Storage items 4, 5, 7, 8), 2.2.2, 2.4.2–2.4.7, all of 2.5 (including 2.5.8), 2.6, 2.8, 3.3 scenario 2, 3.4 properties 7, 9 and 10, and section 7; ARCHITECTURE §3–§6, §10, §12, §14, §15.
- **Files/Packages Touched:**
  - `ARCHITECTURE.md` (part A).
  - `internal/storage/`: `names.go`, `hint.go`, `hint_read.go`, `store.go`, `compact.go`, tests, `testdata/hint_v2.hex`, `FuzzDecodeHint`.
  - `internal/index/`: `UpdateIfBatch` with an exact-match condition, tests.
  - `internal/compactor/`: window job, tombstone rule, tests.
  - `internal/engine/`: `recovery.go`, `recovery_hint.go`, `compact.go`, new `window.go` (selection policy), per-file counters, `options.go`, `stats.go`, tests.
- **Dependencies:** G6.
- **Session split:** parts A–D in the first session; then "Continue group G6b from part E".
- **Parts and Acceptance Criteria:**
  - **A. Architecture first** (you confirm each edit):
    - Update ARCHITECTURE:
      - §3.2: hint v2.
      - §3.3: names with an interval.
      - §3.4: glossary terms *interval*, *window*, *clean predecessors*, *file counters*.
      - §4: per-file `Size`/`Live`/`Tomb` next to `liveBytes`.
      - §5.4: plan by intervals; one hint per surviving output.
      - §5.5: both modes; step 1 with no roll for a step; the tombstone rule; the exact-match swap; window selection.
      - §6: counters; the Store orders files by interval, and an output's ID may exceed the active segment's.
      - §10: `CompactStep`.
      - §12: `-compact-max-bytes`.
      - §14: incremental compaction moves into scope; kept tombstones become an accepted limitation.
      - §15: three decisions:
        - the interval goes in the file name, not in a manifest or the hint;
        - in-place placement, not top placement;
        - an exact-match swap.
    - Propose, for you to apply, the `CLAUDE.md` changes:
      - invariant 4: records are ordered by (interval, offset);
      - invariant 6: supersede by interval containment, plus the window and tombstone rules;
      - the Prohibited list: incremental compaction is no longer out of scope.
  - **B. Names and intervals:**
    - `storage.FileName` carries `Lo`/`Hi` for compaction files, with one `Interval()` helper used everywhere.
    - `ParseFileName` parses `compact_<Lo>_<Hi>_<ID>.{data,tmp,hint,hint.tmp}`.
    - Names that break `Lo ≤ Hi < ID`, and the old `compact_<ID>.*` names, give `ErrBadFileName`.
    - Round-trip and malformed-name tables.
  - **C. Hint v2:**
    - Format: a 32-byte header with the interval; entries of 29 bytes plus the key, with `Type`.
    - A new golden `testdata/hint_v2.hex`, computed independently of the Go code.
    - `hint_v1.hex` and its golden test are removed: DD v1.3 retires the v1 format; the file is not regenerated.
    - Trust rules added: `Type`, tombstone `ValSize`, an interval that differs from the file name, and the v1 magic.
    - `FuzzDecodeHint` is updated.
  - **D. Recovery by intervals (DD 2.4.2–2.4.7):**
    - Supersede by containment in an output with a higher ID; for equal intervals the higher ID wins.
    - A partial overlap fails with `ErrCorrupt` before any disk change.
    - Leftover inputs after any subset of deletions are removed.
    - Replay is by interval; the torn-tail rule uses replay position.
    - The next ID is one above every number in any file name.
    - Every surviving output uses its own hint.
    - Per-file counters are rebuilt from scans and from hints, tombstones included.
    - One table row per rule. Existing recovery and crash tests move to the new names.
  - **E. Store, counters and swap:**
    - The Store lists sealed files in replay order and accepts an output whose ID exceeds the active segment's.
    - Per-file `Size`/`Live`/`Tomb` change wherever KeyDir changes: commit path, replay, swap.
    - A test recomputes the counters from disk after random histories.
    - `UpdateIfBatch` swaps only on an exact `(FileID, ValueOffset)` match.
    - A deterministic test: a `Put` during a step, while the active ID is below `M`, wins over the copy.
  - **F. Compactor on a window (DD 2.5.1–2.5.7):**
    - The job takes a window and the clean-predecessors flag.
    - The tombstone rule of DD 2.5.2.
    - An empty output is still committed.
    - Hint entries carry their `Type`.
    - A full merge is a roll plus every sealed file.
    - Tests:
      - a middle window keeps the tombstones of keys with older stale PUTs, and no key comes back after reopen;
      - with clean predecessors those tombstones are dropped;
      - files outside the window are byte-for-byte unchanged.
  - **G. Policy, API and trigger (DD 2.5.8):**
    - `selectWindow` is a pure function over per-file `(Size, Live, Tomb)`.
    - Its table test covers the budget, the ratio, clean predecessors, a single big file, ties, and no admissible window.
    - `Engine.CompactStep(ctx) (bool, error)`; `Compact` stays a full merge.
    - Option `CompactMaxBytes`, default 256 MiB.
    - The trigger runs steps while the condition holds and a window qualifies.
    - `Stats.Compactions` counts both kinds.
  - **H. Proof:**
    - Property 9: any window, both restart kinds, a crash at a random point, including between deletions.
    - Property 10: optimality, termination, write amplification ≤ (1−r)/r, and files without garbage are never rewritten.
    - Property 7 with several outputs that contain tombstones.
    - The G5 crash sweep also runs a step on a middle window, in all three restart modes.
    - The DD 3.6 rows for Storage item 8, 2.4.2, 2.5.2, 2.5.5 and 2.5.8 name real tests (that table edit is part of this group).
  - **I. Core-size count:** the DD 4.4 command, reported against 3,000.
- **Verification Command:** `make check && go test -race -count=1 -run 'Interval|Window|Incremental|Hint|Recover|Compact|Property' ./internal/storage/ ./internal/index/ ./internal/compactor/ ./internal/engine/ && go test -run '^$' -fuzz FuzzDecodeHint -fuzztime 30s ./internal/storage/ && cloc --quiet --include-lang=Go --fullpath --not-match-f='(_test\.go|/doc\.go|internal/engine/(options|errors)\.go)$' internal/storage internal/index internal/engine internal/compactor`

## G7 — RESP server and the `tinycask` binary (3.5 h)
- [x] Done
- **Branch:** `feature/resp-server`
- **Goal:** A runnable server speaking the DD's RESP2 subset, compatible with `redis-cli` and `redis-benchmark`. Replaces T3.4–T3.6.
- **Read first:** DD 2.1, 2.1.1, 2.8; ARCHITECTURE §9, §12.
- **Files/Packages Touched:** `internal/server/` (`resp.go`, `server.go`, `conn.go`, `commands.go`, tests, `FuzzParseRequest`); `cmd/tinycask/main.go`; `scripts/smoke.sh`; `Makefile` (`smoke`).
- **Dependencies:** G5 (G6 for the `INFO` compaction count).
- **Parts and Acceptance Criteria:**
  - **A. Parser and writer:**
    - `ReadRequest(*bufio.Reader, limits)` handles RESP arrays and inline lines split on runs of spaces/tabs.
    - It is binary-safe, and a clean EOF is distinguishable from a truncated request.
    - There are reply writers for every reply type.
    - Each parser limit is tested at the limit, one above it, and with a huge declared length followed by no data.
    - Truncation is tested at every byte of a sample request.
    - `FuzzParseRequest` is added.
  - **B. Dispatch:**
    - Every command and alias behaves as specified, case-insensitively.
    - Replies are compared byte for byte with the Redis values listed in DD 2.1.1, and each listed difference has a test.
    - One function maps engine errors to codes; anything unexpected becomes `-ERR internal` plus a log line.
    - Wrong arity and unknown commands (including `CONFIG`) keep the connection open; protocol errors close only that connection.
  - **C. Server:**
    - Pipelining: 100 commands in one packet get 100 ordered replies.
    - `MaxConns` is enforced without blocking accept; idle and write deadlines are set.
    - `Shutdown(ctx)` drains connections with no goroutine leaks.
    - Tests use a fake store, plus one integration test with a real engine on `SimFS` over `127.0.0.1:0`.
  - **D. Binary:**
    - All ARCHITECTURE §12 flags exist; invalid or contradictory values give a usage error before the directory is touched.
    - SIGINT/SIGTERM shut down gracefully with exit code 0.
    - `scripts/smoke.sh` checks `PING`, `SET`/`GET`, `DEL`, a binary value, `INFO`, `COMPACT`; then `kill -9`, restart, and the key is still there; then SIGTERM and exit 0; then a second instance on the same directory fails with "locked".
    - `redis-benchmark -t set,get,ping -n 10000 -q` completes; a `CONFIG` warning is fine.
- **Verification Command:** `make check && go test -run '^$' -fuzz FuzzParseRequest -fuzztime 30s ./internal/server/ && ./scripts/smoke.sh`

## G8 — Proof: model and properties, coverage, fuzz hardening (3 h)
- [x] Done
- **Branch:** `test/model-and-properties`
- **Goal:** Evidence that the DD's guarantees hold for any input the generators produce, plus the coverage and fault-point targets. Replaces T4.1 and T4.4.
- **Read first:** DD 2.7.1, 3.3, 3.4 (properties 1, 4, 8), 3.5, 3.6; ARCHITECTURE §13.
- **Files/Packages Touched:** test files across `internal/` (`model_test.go`, property tests); `docs/design-doc.md` section 3.6 only (the traceability table; the hook will ask you); production code only to fix defects found, each with a regression test.
- **Dependencies:** G6b (property 1 covers compaction steps as well as `Compact`).
- **Parts and Acceptance Criteria:**
  - **A. Property 1 (engine model):**
    - The generator covers all three sync policies; values from empty to larger than a segment (and above 1 MiB under raised limits); live and absent deletes; rolls; tears and quota cuts at random bytes; I/O errors; ticks; `Compact`; and limit changes between runs.
    - Each history has several restarts of both kinds.
    - Oracles: exact state after a process crash; a prefix no older than the last durability point after a power loss (DD 2.7.1); an interrupted operation is all or nothing; `Stats` matches the model after every step.
    - `-iterations` flag. The default run takes under 10 s; 2,000 iterations pass locally. Failing seeds are kept as regression cases.
  - **B. Property 4** (one key, many writers, all policies) **and property 8** (group commit: every acknowledged write survives a power loss with many writers; fsyncs ≤ batches).
  - **C. Coverage:**
    - `make cover` shows total > 85% and ≥ 90% for `storage`, `engine` and `compactor`.
    - Every fault point is reached; the final message lists any uncovered line in the core packages with a one-line reason.
  - **D. Hardening:**
    - Every fuzz target runs 5 minutes with no failure; crashers are kept in `testdata/fuzz/` with a fix.
    - `go test -race -count=20 ./...` passes.
    - `make mutate` stays ≥ 90%, now including `compactor`; `MUTATION.md` is updated.
  - **E. Traceability:** DD 3.6 lists a real test for every rule (no "заплановано" left), and each of those tests cites its clause in a comment.
- **Verification Command:** `make check && go test -race -count=1 -run 'TestModel|TestProp' ./internal/engine/ -args -iterations 2000 && make cover && make mutate && go test -race -count=20 ./...`

## G9 — Benchmarks, report, documentation and release (3 h)
- [x] Done
- **Branch:** `chore/benchmarks-and-release`
- **Goal:** Numbers for DD 4.1 including both extensions, a README, docs that match the code, and a tagged release. Replaces T4.2, T4.3 and T4.5.
- **Read first:** DD 4.1, 4.3, 4.4; ARCHITECTURE §13, §14.
- **Files/Packages Touched:** `internal/engine/bench_test.go`; `scripts/bench.sh`; `Makefile` (`bench`, `bench-e2e`); `BENCHMARKS.md`; `README.md`; `ARCHITECTURE.md` and `docs/design-doc.md` **only for factual corrections, each confirmed by you**.
- **Dependencies:** G7, G8.
- **Parts and Acceptance Criteria:**
  - **A. Engine benchmarks:**
    - `BenchmarkGet`, `BenchmarkPut`, `BenchmarkMixed` (80/15/5) and `BenchmarkMixedDuringCompaction` (about 200 MB), on `OSFS` with 16-byte keys and 256-byte values.
    - Each uses `b.RunParallel` and reports `p99-ns/op` and `ops/s`.
    - Plus `BenchmarkPutAlways` with group commit on and off, `BenchmarkOpen` for 1M keys with and without hints, and the 1M-key memory measurement.
    - Plus `BenchmarkCompactStepVsFull` (DD 4.1, "Інкрементальне злиття"): bytes written per byte reclaimed, peak extra disk, and P99 during the merge, for steps and for one full merge on the same data.
    - Nothing asserts on timing. `make bench` runs them; today it runs nothing.
  - **B. End to end:**
    - `scripts/bench.sh` runs `redis-benchmark` with 50 clients: GET only, SET only, the mixed run, and the mixed run during `COMPACT`.
    - `BENCHMARKS.md` records hardware, OS, Go version, policy and commands, plus a table against each DD target marked met or not met, with a paragraph for each miss.
  - **C. README:**
    - What it is, quick start, commands and the differences from Redis, flags, durability modes, how to run tests, fuzzing, mutation testing and benchmarks, known limitations.
    - Links to the DD, ARCHITECTURE, `BENCHMARKS.md` and `MUTATION.md`.
  - **D. Doc sync:** Opus lists every place where the code differs from ARCHITECTURE or the DD, and you approve each fix individually.
  - **E. Release:**
    - The final core LOC count, from the DD 4.4 command, is reported against ≥ 3,000.
    - `make check` and `./scripts/smoke.sh` pass on a clean clone; then you tag `v0.1.0`.
- **Verification Command:** `make check && make bench && ./scripts/bench.sh && test -s BENCHMARKS.md && ./scripts/smoke.sh && git status --short`

## G10 — Design doc v1.4, bugs 4 and 5 (3 h)
- [x] Done
- **Branch:** `fix/early-final-bugs`
- **Goal:** Settle every document decision from the early-final review first (as after the midterm: docs before code), then fix the two open confirmed bugs. Bug 6 is already fixed (G8) and needs no work.
- **Read first:** `EARLY_FINAL_FEEDBACK.md` §6 (cluster H and "Decisions to write down"), §15 (bugs 4 and 5), Appendix C (tests H4, H5, H5b); DD 1.2, 2.1, 2.1.1, 2.2.2, 2.3.3.4, 2.4.6, 2.8, 3.2, 4.4; ARCHITECTURE §3.2, §3.3, §8, §9, §12, §14.
- **Files/Packages Touched:** `docs/design-doc.md`, `ARCHITECTURE.md` (the hook asks you for each edit); `cmd/tinycask/main.go`; `internal/engine/errors.go`; `internal/server/errors.go`, `commands.go`; their tests.
- **Dependencies:** G9.
- **Parts and Acceptance Criteria:**
  - **A. Design doc v1.4 and ARCHITECTURE** (Opus proposes each change, you confirm each; a new changelog section for v1.4 with a reason per change):
    - DD 2.3.3.4: an 11th engine error `ErrIO` for a failed system call; the fallback for an unmatched lower-layer error is `ErrIO`; `ErrCorrupt` stays for records and hints that failed validation. ARCHITECTURE §8 and §9 get the reply for `ErrIO`.
    - DD 2.8 item 1 restored: every parameter has a flag, including `-compact-max-bytes` and an idle-timeout flag; ARCHITECTURE §12 rows to match.
    - The decisions the report asks to write down: pipeline depth and the write timeout a client may rely on (DD 2.1); every parser limit and syntax rule that differs from Redis (8 arguments, 1 MiB bulk, 64 KiB inline line, bare `LF` rejected, `$004` and `$-0` accepted) in DD 2.1.1; the `SET a b c` reply, the error texts and the exit codes (2 for a flag error, 1 for a failed `Open`) as deliberate choices; `Open` with a file ID of 4294967295; how a name such as `compact_…_0000000003.data.tmp` is treated (DD 2.1 item 5); one `CompactRatio` range everywhere; whether "value above the limit" over the socket is a protocol error or `-ERR … value too large` (DD 2.8).
    - DD 3.2: how the byte-for-byte Redis comparison runs (skips without `redis-server`; CI installs Redis 8.12 and always runs it).
    - The fourth extension, **hint files for sealed segments**, specified for G11: removed from the non-goals (DD 1.2, ARCHITECTURE §14); file names (ARCHITECTURE §3.3); when the hint is written (after a roll, by an owned background writer, and for sealed segments without a hint at `Open`); sync order (hint fsynced before its rename, directory synced after); trust rules (DD 2.4.6: never trusted over its data file, never used for the file that gets the torn-tail search rule); a failed hint write never affects data and only means a full scan; what a merge does with its inputs' hints; the benchmark target (DD 4.1) and the core-size note (DD 4.4).
  - **B. Bug 4, flags:** `-compact-max-bytes` and the idle-timeout flag with positivity checks. The report's test H4, renamed by what it checks, passes; `TestParseConfig_Defaults` and `TestParseConfig_Values` cover both fields.
  - **C. Bug 5, `ErrIO`:**
    - `translate` falls back to `ErrIO`; `TestTranslate_Table` gets an "other I/O error" row; the about 15 tests that expected the old fallback are updated to the new class, not loosened.
    - The report's tests H5 (`mkdir` fails with permission denied) and H5b (`SET` while a write fails with an I/O error, through the server) pass under names that say what they check.
    - The server reply for `ErrIO` follows the decision of part A and has a `commands_test.go` row.
- **Verification Command:** `make check && go test -race -count=1 -run 'ParseConfig|Translate|UnusableDirectory|FailedWrite' ./cmd/tinycask/ ./internal/engine/ ./internal/server/`

## G11 — Hint files for sealed segments, the fourth extension (4 h, may take two sessions)
- [x] Done
- **Branch:** `feature/segment-hints`
- **Goal:** `Open` reads a trusted hint for every sealed segment and scans only the data no hint covers, which removes the known limitation "startup time is proportional to the data not covered by a trusted hint" (ARCHITECTURE §14). It is also the genuine core work that takes the core to ≥ 3,000 lines; never pad code to reach the number.
- **Read first:** DD v1.4 as written in G10 (1.2, 2.2.2, 2.4.6, 2.5.4, 2.7.2, 4.1, 4.4); ARCHITECTURE §3.2, §3.3, §5.4, §5.5, §5.6, §6, §7.
- **Files/Packages Touched:** `internal/storage` (hint naming and writing for segments), `internal/engine` (roll, `Open`, `Close`, recovery plan and hint path), `internal/compactor` only if a merge must handle its inputs' hints; their tests; `BENCHMARKS.md` (the `BenchmarkOpen` row).
- **Dependencies:** G10 (part A specifies the extension).
- **Parts and Acceptance Criteria:**
  - **A. Writing:** after a roll, an owned background writer (context + `WaitGroup`, invariant 11) writes the hint of the sealed segment through the same writer as merge outputs: `.tmp`, fsync, rename, directory sync (invariant 7). `Close` cancels or waits for it. At `Open`, sealed segments without a hint are queued. Writing never holds `KeyDir.mu` and never blocks `Put`.
  - **B. Reading:** recovery uses a segment hint only under the DD 2.4.6 trust rules and never for the file that gets the torn-tail search rule; a rejected or missing hint falls back to a full scan of that file. Counters (`Size`, `Live`, `Tomb`) are the same either way.
  - **C. Compaction and drop:** a merge deletes the hints of its inputs with the inputs, in the order DD v1.4 gives; a crash between the steps never leaves a hint trusted for a file that no longer exists.
  - **D. Tests:**
    - Crash at every point of a hint write and of a merge that drops hinted inputs, both restart kinds (the existing crash-point loop).
    - Fault tests for every call of the writer (failed write, sync, rename, directory sync): data is never affected; `Open` falls back to a scan.
    - Property 7 (DD 3.4) extended: the KeyDir from segment hints equals the KeyDir from a full scan; the model test runs with segment hints on.
    - Every reopen in `reopen()` checks both ways (with and without hints).
  - **E. Numbers:** `BenchmarkOpen` for 1M keys with and without segment hints, recorded in `BENCHMARKS.md`. Core LOC by the DD 4.4 command, and by the Professor's classification (Appendix A of the report), both reported against ≥ 3,000.
- **Verification Command:** `make check && go test -race -count=1 -run 'Hint|Crash|Fault|Model|Prop' ./internal/... && make bench`

## G12 — Deterministic tests for missed sabotages and negative scenarios (3.5 h)
- [ ] Done
- **Branch:** `test/sabotage-gaps`
- **Goal:** Every sabotage of the report that was missed, caught only by a randomized property, caught only in some runs or caught only as a hang gets one deterministic test, and every "missing" or "partly" cell of the report's negative-scenario table gets a test or a written reason.
- **Read first:** `EARLY_FINAL_FEEDBACK.md` §9, §12, §13 (real gaps), §14, Appendix B (diffs of sabotages 21, 28, 37, 39, 40, 41, 45, 48), Appendix C (check tests).
- **Files/Packages Touched:** test files in `internal/engine`, `internal/server`, `internal/storage`, `cmd/tinycask`; `internal/engine/commit.go` and `options.go` only for one new test hook between enqueueing a request and the leader check (sabotage 40).
- **Dependencies:** G11 (new tests then cover segment hints too).
- **Parts and Acceptance Criteria:**
  - **A. Missed sabotages** (the report's check tests, renamed by what they check, with no report ids in names or comments):
    - 28: `CompactStep` through the real window policy over a window with a dirty predecessor keeps the tombstone, then reopens with and without hints; property 10b reopens and compares with the model after each step.
    - 37: `Close` does not return while a merge is held at `afterCopy`.
    - 39: `INFO` with a fake whose `Segments` and `DataFiles` differ.
    - 41: many simultaneous `Compact` callers never run two merges at once.
    - 45: a client that sends a request every 200 ms outlives a 600 ms idle timeout.
    - 48: a damaged value in a **sealed** segment gives `ErrCorrupt` from `Get`.
    - 21: the `TestWindow_Select` row `fc(100, 50, 50)`, `fc(100, 40, 30)`, budget 100, ratio 0.5 → `Start: 1`.
    - 40: a hook test that holds the first writer after it enqueues, starts a second, and fails at a deadline naming the stuck commit (not at the test timeout).
    - Each of the eight sabotage diffs is replayed in a scratch copy (never a branch of this checkout) and fails the suite in 10 of 10 runs; the replay results go in the final message.
  - **B. Negative scenarios:**
    - Options validation checks the specific message (`ErrorContains`) or a sentinel, so an unrelated `Open` failure cannot pass.
    - `Delete` with a failed fsync, directory sync and truncate (not only through `Put`).
    - A damaged sealed file, then `Compact` and `CompactStep`: the merge fails and `Get` still reports `ErrCorrupt`.
    - `CompactStep` on a read-only engine (`ErrReadOnly`, no file changed) and after `Close` (`ErrClosed`); `Close` on a read-only engine returns nil, twice.
    - Through TCP to the real engine: a key of 1,024 bytes (`+OK`), 1,025 bytes (`-ERR … key too large`), a value of exactly 1 MiB, the "value above the limit" row as DD v1.4 defines it (with a smaller `-max-value-size`), a read-only engine, a closed engine, and two clients writing one key.
    - `requireTranslatedIO` in `TestFault_EveryOpenCallFails` replaced by a table of call → exact expected error.
  - **C. Mutation gaps and fault points:** the parser gets `$\r\n` (error, no panic); a failed `readExact` while reading a hint (DD 3.5: every fault point executed).
- **Verification Command:** `make check && go test -race -count=10 -run 'Close|Info|Compact|Idle|Get|Window|Hook|Delete|ReadOnly|Server' ./internal/... ./cmd/...`

## G13 — Reference and end-to-end tests, test quality (3.5 h)
- [ ] Done
- **Branch:** `test/reference-and-e2e`
- **Goal:** The kinds of test that need something from outside the code (a reference server, the real binary) exist, and the suite is easier to read and harder to fool.
- **Read first:** `EARLY_FINAL_FEEDBACK.md` §7, §9 ("Comparison with Redis", "End to end", "Documents compared with the code", "Oracles"), §10 (generator reach), §11, §16; DD 2.1.1, 3.2, 3.4; ARCHITECTURE §12, §13.
- **Files/Packages Touched:** `cmd/tinycask/*_test.go`; `.github/workflows/ci.yml`; test files and helpers across `internal/`; `internal/engine/options.go` and `internal/compactor/compactor.go` (hook layout only); `internal/vfs/vfstest/promises.go` (a comment).
- **Dependencies:** G12.
- **Parts and Acceptance Criteria:**
  - **A. Redis comparison (DD 3.2):** a test in `cmd/tinycask` starts `redis-server` on a free port and TinyCask in-process, sends every request DD 2.1.1 requires to be identical (plus the listed differences, which it allows), and compares bytes. It skips when `redis-server` is not on the `PATH`; the CI job installs Redis 8.12 and fails if the test skipped there.
  - **B. End to end:** a test runs `go build` into a temporary directory, starts the binary on a free port with `-compact-max-bytes`, sends `SET`/`GET`, stops it with `SIGTERM` and expects exit code 0; a bad flag gives exit code 2.
  - **C. Docs held to the code:** a test compares the flag names and defaults of ARCHITECTURE §12 with the flag set of `parseConfig`.
  - **D. Readability:**
    - No report ids ("sabotage N", "midterm bug H1") or roadmap ids (`G6`, `G6b`…) in any comment; describe the behaviour, keep `DD x.y`.
    - The seven test hooks of `engine.Options` in one unexported `testHooks` struct; `compactor.Job`'s two exported hooks in one `Hooks` field.
    - Fault tests find the ordinal of the failing call from the simulator's call log (counted from a mark), not by hand.
    - The five multi-behaviour tests of the report's §11 split, one behaviour per test.
    - `testOptions(lim, mods...)` with `withSync`, `withSegmentSize`; power-loss tests show their sync policy.
    - `recordSize` in tests computed from the DD 2.2.1 layout (`headerSize = 21`), not from `storage.RecordSize`.
  - **E. Generator reach:** weighted value sizes (0, 1, 100, 255, 256, 4,096, 65,536 and random), key lengths from 1 to the limit + 1, `MaxValueSize` per run, all three sync policies in property 9 with the DD 2.7.1 prefix oracle, and a storage log longer than one 64 KiB read chunk. A reach test calls each generator 1,000 times and asserts the extremes appear.
  - **F. Oracles:** `vfstest/promises.go` says what the simulator does not model (garbage bytes after a power loss, data loss after a failed fsync); the invariant checker gets its own offset arithmetic from DD 2.2.1 instead of production `RecordOffset`/`ValueOffset`.
- **Verification Command:** `make check && go test -race -count=1 ./cmd/tinycask/ && go test -race -count=3 ./...`

## G14 — Pre-final self-review (3 h)
- [ ] Done
- **Branch:** `test/self-review`
- **Goal:** Run the Professor's grading process on ourselves before the final: fresh sabotages, a bug hunt for combinations, a review of mutation survivors, a comparison with Redis on new inputs, and a check of every document claim. Fixing only the listed findings is not enough (midterm priority 5; early-final §17).
- **Read first:** `EARLY_FINAL_FEEDBACK.md` §1 (how terms are defined), §8, §12, §13, §14 (the nine sabotage categories), §16; `MIDTERM_FEEDBACK.md` §10–§12; DD 3.5, 3.6.
- **Files/Packages Touched:** new `SELF_REVIEW.md`; `MUTATION.md`; `README.md`; `BENCHMARKS.md`; DD 3.6 (the hook asks you); test files across `internal/`; production code only to fix defects found, each with a regression test.
- **Dependencies:** G13.
- **Parts and Acceptance Criteria:**
  - **A. Sabotage round:**
    - At least 20 new sabotages, designed from the DD and the code without looking at the tests, covering all nine categories of the early-final §14 list, and including segment hints, `ErrIO` and the new flags.
    - Each one is applied in a temporary copy of the repository under the scratchpad (never as a branch of this checkout), run with `make test` several times, and recorded in `SELF_REVIEW.md` as CAUGHT, INTERMITTENT or NOT CAUGHT, with the catching test.
    - Every sabotage that is not CAUGHT gets a deterministic test.
  - **B. Negative-scenario matrix:** rebuild the early-final §12 table (operations × failure classes) for the finished system, including segment hints and the server; every "missing" or "partly" cell gets a test or a written reason.
  - **C. Mutation review:** a fresh `make mutate`. `MUTATION.md` is marked as the record of one run with the measured commit hash; every survivor is classified (real gap, equivalent, defensible) and keyed by file, mutation type and the source line's text, not by line number; real gaps get tests.
  - **D. Combination hunt:** at least five two-condition scenarios not yet tested (for example a step during a power loss after a restart, a rejected segment hint plus a torn newest segment, a group-commit batch that spans a roll with a failed sync, a hint write cancelled by `Close`), as tests. Any bug found is fixed.
  - **E. Claims:** every claim in `README.md`, `BENCHMARKS.md`, DD 3.5/3.6 and ARCHITECTURE §12–§14 checked against a run; DD 3.6 regenerated from the clauses the tests cite; final core LOC reported. You tag the release.
- **Verification Command:** `make check && test -s SELF_REVIEW.md && make mutate && go test -race -count=5 ./...`

---

## Risks and what to cut first

| Risk | Signal | Response |
| --- | --- | --- |
| A group is too large for one session | not green after one session, or context heavy | Commit the finished parts, continue from the next part in a fresh session |
| Core below 3,000 at the G6 checkpoint | cloc projection < 3,000 | Add G6b with a third extension the user picks; update the DD first |
| Compactor (G5) overruns | not green after 2 sessions | Keep manual `COMPACT`; move the automatic trigger to the end of G6 |
| Property 1 keeps finding bugs | G8 exceeds 5 h | Good news, but time-box: fix what is found, lower the default iteration count, keep open seeds as regression cases |
| Performance targets missed | G9 numbers below the DD table | Report honestly in `BENCHMARKS.md`; no caching or other new features |
| `redis-benchmark` incompatibility | handshake commands fail the run | Answer the specific command with a harmless reply inside G7; do not implement more of Redis |
| Segment hints (G11) overrun | not green after two sessions | Ship writing at roll and reading at `Open` first (parts A, B, D); hint backfill at `Open` can wait. Do not drop the crash tests |
| Core still below 3,000 after G11 | G11 part E count < 3,000 | Stop and ask; never pad code |
| Time runs short | fewer groups done than planned | Cut in this order: G13 parts D–F, part D of G14, G13 part C |

Never cut: G1, G2, G3, G5 part D, G8 part A, G10, G11, G12 part A, G14 parts A and C. The first five are the project's crash-safety claim; the rest are the open findings of the early-final review and the process the final grading repeats.
