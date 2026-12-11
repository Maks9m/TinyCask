# Pre-final self-review

The grading process of `EARLY_FINAL_FEEDBACK.md` (§1, §8, §12–§14, §16), run on ourselves before the final submission (ROADMAP G14): fresh sabotages designed without the tests, the negative-scenario matrix for the finished system, a fresh mutation run, combinations of two conditions, and a check of the documents' claims. This file records one review of commit `36b51d7` (`main` after G13) plus the tests this review added; the numbers are of that moment, not maintained.

Terms (CAUGHT, INTERMITTENT, NOT CAUGHT, real gap, equivalent, defensible, the nine sabotage categories) are those of `EARLY_FINAL_FEEDBACK.md` §1 and §14.

## A. Sabotage round

**Result: 22 of 24 caught cleanly. Two were caught only weakly: one by a 10-minute hang, one by an unrelated flaky test. Both now have deterministic check tests. None was not caught and none failed to build. The round also found a flaky test in the clean suite, `TestServer_IdleTimeout`. It was first recorded as open, then researched and fixed (below), along with a second flaky server test found while reproducing it.**

- **How the bugs were designed.** A separate agent wrote the 24 bugs in a copy of the repository with every `_test.go`, `testdata/` folder, review file and test-trace section (DD §3, ARCHITECTURE §13) removed. It worked from the design doc, ARCHITECTURE and the production code only.
- **What they cover.** All nine categories of `EARLY_FINAL_FEEDBACK.md` §14 (at least two each), including:
  - segment hints (01, 06, 09, 14, 20, 22, 24);
  - `ErrIO` versus `ErrCorrupt` (11, 17);
  - the new flags `-compact-max-bytes` and `-idle-timeout` (05, 12, 13).
- **How each was run.** Every diff was applied to a scratch copy of `36b51d7`, with the suite as it was before this review. Each ran with `go test -race -count=1 ./...`: three runs, then ten if any run passed. The clean suite failed 0 of 2 runs before the round.

| # | Category | Target | Result | Caught by (first tests listed) |
| :--- | :--- | :--- | :--- | :--- |
| 01 | consistent error | hint header CRC skips the size field (writer and reader) | CAUGHT 3/3 | `TestHint_TrustRules`, `TestHint_GoldenV2` |
| 02 | consistent error | `KiB` = 1000 in the size table used by flag `Set` and `String` | CAUGHT 3/3 | `TestParseConfig_Values`, `TestByteSize` |
| 03 | spec misreading | merge trigger uses `>` at the ratio threshold | CAUGHT 3/3 | `TestAutoCompact_DueAtExactThresholds` |
| 04 | spec misreading | window budget exclusive (`>=`) | CAUGHT 3/3 | `TestWindow_Select`, `TestProperty_WindowPolicyIsOptimal` |
| 05 | spec misreading | `-idle-timeout 0` accepted | **weak: hang only** (3/3 timed out at 600 s) | now `TestRun_InvalidValues/zero_idle_timeout` *(changed)*, in 0.03 s |
| 06 | classic failure mode | `.hint.tmp` renamed without fsync | CAUGHT 3/3 | `TestStore_HintWriteOrder`, `TestCrash_InterruptedCompaction` |
| 07 | classic failure mode | torn-tail repair not synced | CAUGHT 3/3 | `TestFault_EveryOpenCallFails` |
| 08 | seam | merge step syncs the active segment only for `-sync never` | CAUGHT 3/3 | `TestModel_EngineMatchesModel`, `TestCrash_CompactWriteDuringCopyThenPowerLoss` |
| 09 | data-dependent | empty hint rejected | CAUGHT 3/3 | `TestHint_EmptyOutput`, `TestStore_SegmentHintOfAnEmptySegment` |
| 10 | data-dependent | bulk of exactly the limit refused | CAUGHT 3/3 | `TestReadRequest_Limits`, `TestServer_DefaultLimitsThroughTheEngine` |
| 11 | classic failure mode (`ErrIO`) | failed `pread` reported as `ErrCorrupt` | CAUGHT 3/3 | `TestFault_StoreReadAt`, `TestTranslate_Table` |
| 12 | seam | `-compact-max-bytes` wired to the minimum | CAUGHT 3/3 | `TestParseConfig_Values`, `TestParseConfig_Defaults` |
| 13 | seam | `-idle-timeout` value not passed to the server | CAUGHT 3/3 | `TestParseConfig_Values` |
| 14 | seam | a roll queues the new active segment for a hint | CAUGHT 3/3 | `TestSegmentHint_LastSegmentScanned`, `TestFault_SegmentHintWriter` |
| 15 | bypassed helper | `Get` skips the key check | CAUGHT 3/3 | `TestEngine_SizeLimits` |
| 16 | bypassed helper | command names folded with Unicode `ToUpper` | CAUGHT 3/3 | `TestDispatch_CaseInsensitive` |
| 17 | classic failure mode (`ErrIO`) | scan I/O error during `Open` reported as `ErrCorrupt` | CAUGHT 3/3 | `TestRecover_FaultsFailOpenHarmlessly`, `TestFault_EveryOpenCallFails` |
| 18 | state or lifecycle | next file ID reuses the active ID after `Open` | CAUGHT 3/3 | `TestSegmentHint_StartupReadsHintsNotSegments`, `TestCompact_CancelStopsMerge` |
| 19 | state or lifecycle | `Compactions` counts failed merges | CAUGHT 3/3 | `TestStats_CompactionsCountsCompletedMerges` |
| 20 | state or lifecycle | a rejected segment hint is not queued for rewriting | CAUGHT 3/3 | `TestSegmentHint_RejectedHintFallsBackToScan`, `TestFault_SegmentHintRecoveryRemoveRejected` |
| 21 | concurrency | group-commit batch aliases the queue | CAUGHT 3/3 | `TestAutoCompact_NoMergeBelowThreshold`, `TestServer_ClosedEngine` |
| 22 | concurrency | hint writer wake-up channel unbuffered (push lost) | **INTERMITTENT 1/10, unrelated test** | now `TestSegmentHint_PushWhileWriterBusyLeavesAWakeup` *(new)* |
| 23 | partial results | failed append truncated to `off+n`, not `off` | CAUGHT 3/3 | `TestFault_StoreAppend_FailedWriteIsTruncatedAway`, `TestFault_NoSpace` |
| 24 | partial results | short hint write ignored | CAUGHT 3/3 | `TestFault_CompactHint`, `TestFault_SegmentHint` |

### 05: `-idle-timeout 0` accepted (caught only by a hang)

**The change.** `check` refuses `idleTimeout < 0` instead of `<= 0`. A zero value then reaches the server, which silently uses the 5-minute default. ARCHITECTURE §12 says every non-positive value is a usage error.

**Why the suite only hung.** The table case `"zero idle timeout"` in `TestRun_InvalidValues` existed. But it called `run` with `context.Background()`, so a flag accepted by mistake made `run` open the directory and serve on `:6380` until the 10-minute test-binary timeout. A wrong flag check cost ten minutes and a goroutine dump, not a failed assertion.

**The check.** Both `run` tables in `cmd/tinycask/main_test.go` now pass `stoppedContext()`, a context canceled before the call. An accepted flag makes `run` open, serve and stop at once. The case then fails in 0.03 s on the exit code, the missing `-idle-timeout` diagnostic and the data directory that now exists. Result: passes clean, fails sabotaged.

### 22: lost wake-up of the segment hint writer (INTERMITTENT, by an unrelated test)

**The change.** The writer's `wake` channel is made unbuffered. `push` sends without blocking, so a push made while the writer is not waiting (it is busy, or has just found the queue empty) is dropped. The writer then sleeps with a segment queued until the next roll. DD 2.2.3.1 and the comment on `wake` say such a push is not lost.

**Why the suite misses it.** No test pushes while the writer is between "queue empty" and "waiting":
- The engine tests use `manualSegmentHints`, which drains the queue by hand.
- The background-writer tests push while the writer is blocked inside a hint, and the writer drains the queue in the same loop before it waits again.

The one failing run was `TestServer_IdleTimeout` in `internal/server`, which does not use the hint queue. That test was flaky (see below, since fixed), so the sabotage was in effect **not caught**.

**The check.** `TestSegmentHint_PushWhileWriterBusyLeavesAWakeup` pushes with nobody waiting and requires a wake-up signal to be pending, then the IDs in order. It checks the channel's contract directly, because the code has no seam to stop the writer between "queue empty" and "waiting". Result: passes clean, fails sabotaged.

### A flaky test the round found in the clean suite (researched and fixed after the first report)

`TestServer_IdleTimeout` (`internal/server/server_test.go`) failed once in the ten runs of sabotage 22. That sabotage changes only `internal/engine`, which the server tests do not use, so this is a failure of the clean suite. The test failed at its first step after 0.07 s: the client sent `PING` and read `EOF` instead of `+PONG`. The mutation run was going at the same time, so the machine was loaded.

When the round ended this was recorded as open, with the cause only suspected. A 1 s timeout tried during the review was reverted, because it would only have made the suite green. The cause was then researched and fixed, as below.

**Cause (confirmed by forcing it).** The server arms a real-time read deadline of `IdleTimeout` (50 ms in the test) before it reads each request. Two pauses fire it before the `PING` is read:
- a pause of the test between `dial` and sending `PING`;
- a pause of the server between arming the deadline and reading. Go fails a read whose deadline has passed even when data is waiting.

The server then closes the connection as idle without a reply, which is the `EOF` the test saw. A 100 ms pause forced at either point makes the old test fail every time (3 of 3 each), with the same message as the original failure. Under plain load the failure is rare: the old test did not fail in 2,400 runs on its own or in 160 runs of the whole server package beside the engine tests.

**Fix.** The test no longer uses a real short deadline. A test-only wrapper around the accepted connection (`idleConn`) records each idle deadline the server sets and arms nothing. The test checks that each deadline equals `IdleTimeout` (1 h, within the 10 s guard). It then fires the deadline itself, once the server has armed it again after the reply. The server code is unchanged for this.
- With both forced pauses, or with 100 ms pauses at every step of the test, the new test passes.
- Two realistic bugs still fail it, 3 of 3 each: the deadline armed only once at connect ("the server set no idle deadline"), and the deadline taken from `WriteTimeout` instead of `IdleTimeout`.
- `TestServer_ActiveConnectionOutlivesIdleTimeout` still checks against the real clock that the deadline counts from the last request, with a 1 s timeout.

**A second flaky test, found while reproducing the first.** `TestServer_ShutdownDeadlineCancelsCommands` failed once in the 160 package runs, at its last check. It expected the connection to be closed with nothing sent. But `Shutdown` cancels the running `COMPACT` before it closes the connections, so the canceled command's `-ERR internal` reply can get out first. Either order is correct server behaviour. A 100 ms pause forced in `Shutdown` between the two steps makes the old test fail 3 of 3. The test now accepts the connection ending with nothing sent or with exactly that reply, and passes with the pause.

**After both fixes:** 160 runs of the whole server package beside the engine tests, and 1,200 runs of each of the three changed server tests under load, all pass.

### What the misses have in common

- **A test that cannot fail fast.** A command-line test that serves on a real context turns "accepted by mistake" into a hang. A canceled context keeps the same check and makes it fail fast.
- **The wake-up path is never reached.** Every test that exercises the hint writer either drains the queue by hand or pushes while the writer is busy writing. The interleaving "queue looked empty, then push, then wait" never happens. The fix tests the contract of the one primitive that makes it safe.
- **Timing-based tests.** Three server tests assumed the scheduler would run things in a given order or within 50 ms: the idle timeout, the reply on a canceled command, and the `Shutdown` mutant of part C. Each now either controls the step it waits for (a wrapped connection, a hook) or accepts every order the server allows.

## B. Negative-scenario matrix

The table of `EARLY_FINAL_FEEDBACK.md` §12, rebuilt for the finished system: segment hints (reader and background writer) and the binary are new rows, and every cell names the tests that check the specific error **and** the state afterwards. "—" is a cell that does not apply, with the reason under the table. Tests marked *(new)* were added by this review.

| Operation | Invalid argument | Closed | Read-only | Lower layer fails | Damaged bytes | Two failures / same key |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| `Open` | `TestOpen_RejectsNegativeSegmentSize`, `TestOpen_RejectsBadSyncOptions`, `TestOpen_RejectsBadAutoCompactOptions` (message checked) | — ¹ | `TestRecover_FileIDsExhausted`, `TestFault_RegisterSyncFails` ² | `TestFault_EveryOpenCallFails` (call → exact error), `TestOpen_UnusableDirectoryIsAnIOError` | `TestRecover_CorruptLowerFileFailsOpen`, `TestRecover_DamageInsideHighestFileFailsOpen`, `TestProperty_RecoveryDecidesByDamageLocation` | `TestCrash_RestartThenPowerLoss`, `TestCrash_RejectedSegmentHintAndTornNewestSegment` *(new)* |
| `Put` | `TestEngine_SizeLimits` | `TestEngine_CloseIsIdempotentAndFinal` | `TestSync_AlwaysFailedSyncMakesReadOnly`, `TestFault_FailedTruncateMakesReadOnly` | `TestFault_FailedAppendIsRolledBack`, `TestFault_NoSpace`, `TestServe_FailedWriteRepliesIOErrorNotCorrupt` | — ³ | `TestHook_AfterAppendSameKeyPuts`, `TestCommit_GroupFailedTruncateFailsEveryWaiter` |
| `Get` | `TestEngine_SizeLimits` (empty key) | `TestEngine_CloseIsIdempotentAndFinal` | `TestReadOnly_FileIDsExhausted` (reads keep working) | `TestFault_ReadErrorIsTranslated` | `TestEngine_GetDetectsBitRotInValue`, `TestEngine_GetDetectsBitRotInSealedSegment`, `TestCompact_TrustedSegmentHintHidesDamageUntilMerge` *(new)* | `TestHook_AfterLookupRetriesDroppedFile`, `TestHook_AfterLookupThreeMissesIsCorrupt` |
| `Delete` | `TestEngine_SizeLimits` (empty key) | `TestEngine_CloseIsIdempotentAndFinal` | `TestServer_ReadOnlyEngine` (`DEL` of a present key) | `TestFault_DeleteDamageMakesReadOnly` (fsync, directory sync, truncate), `TestFault_FailedTombstoneKeepsKey` | — ³ | `TestHook_AfterDeleteCheckSameKeyDeletes`, `TestCommit_GroupDeleteSeesEarlierBatchEntries` |
| `Compact` | — ⁴ | `TestCompact_RefusedWhenReadOnlyOrClosed` | `TestCompact_RefusedWhenReadOnlyOrClosed`, `TestFault_SegmentHintFsyncThenMerges` *(new)* | `TestFault_Compact`, `TestFault_CompactNoSpace`, `TestFault_CompactReadsAndShortWrites` | `TestCompact_DamagedSealedFileFailsMerge`, `TestCompact_TrustedSegmentHintHidesDamageUntilMerge` *(new)* | `TestCompact_SimultaneousCallersRunOneMerge`, `TestCompact_ConcurrentCloseWaitsForTheFirst`, `TestCrash_SegmentDroppedWhileItsHintIsRenamedThenPowerLoss` *(new)* |
| `CompactStep` | — ⁴ | `TestIncremental_StepAfterClose` | `TestIncremental_CompactStepOnReadOnlyEngine`, `TestFault_SegmentHintFsyncThenMerges` *(new)* | `TestFault_IncrementalFailures`, `TestFault_IncrementalNoSpace` | `TestCompact_DamagedSealedFileFailsMerge/CompactStep` | `TestIncremental_SingleFlightAcrossModes`, `TestCrash_StepAfterRestartThenPowerLoss` *(new)* |
| `Close` | — ⁴ | `TestEngine_CloseIsIdempotentAndFinal` | `TestClose_ReadOnlyEngine`, `TestFault_SegmentHintFsyncThenMerges` *(new)* | `TestFault_CloseSyncFailure` | — ³ | `TestClose_RacesGetAndPut`, `TestCompact_CloseWaitsForRunningMerge`, `TestSegmentHint_CloseStopsTheWriter` |
| Server commands | `TestReadRequest_ProtocolErrors`, `TestReadRequest_Limits`, `TestDispatch_WrongArity`, `TestServer_DefaultLimitsThroughTheEngine` | `TestServer_ClosedEngine` | `TestServer_ReadOnlyEngine` | `TestServe_FailedWriteRepliesIOErrorNotCorrupt`, `TestServer_GetReadFailureAndDamageThroughTheEngine` *(new)* | `TestServer_GetReadFailureAndDamageThroughTheEngine` *(new)*; damaged requests: `TestReadRequest_TruncatedAtEveryByte`, `FuzzParseRequest` | `TestServer_TwoClientsWriteOneKey` |
| Hint reader (compaction outputs) | — ⁴ | — ¹ | — ⁵ | `TestFault_HintRecoveryRead`, `TestFault_HintRecoverySizeData`, `TestFault_HintRecoveryRemoveRejected` | `TestHint_TrustRules` (storage and engine), `TestHint_RejectsWrongDataFile`, `FuzzDecodeHint` | partly ⁶ |
| Segment hint reader | — ⁴ | — ¹ | — ⁵ | `TestFault_SegmentHintRecoveryRead`, `TestFault_SegmentHintRecoverySizeData`, `TestFault_SegmentHintRecoveryRemoveRejected` | `TestSegmentHint_RejectedHintFallsBackToScan`, `TestSegmentHint_TornLastSegmentLosesItsHint` | `TestCrash_RejectedSegmentHintAndTornNewestSegment` *(new)* |
| Segment hint writer | `TestStore_SegmentHintRefusals` | `TestSegmentHint_CloseStopsTheWriter`, `TestStore_SegmentHintOfAnEmptySegmentCanceled` *(new)* | `TestSegmentHint_ReadOnlyWritesNothing` | `TestFault_SegmentHintWriter`, `TestCrash_SegmentHintWrite`, `TestFault_SegmentHint` | `TestStore_SegmentHintOfADamagedSegment` | `TestCrash_SegmentDroppedWhileItsHintIsRenamedThenPowerLoss`, `TestFault_SegmentHintFsyncThenMerges` *(both new)* |
| Binary (`cmd/tinycask`) | `TestRun_InvalidValues`, `TestBinary_BadFlagExitsWithUsageCode` | `TestBinary_ServesAndStopsOnSignal` (`SIGTERM`, exit 0) | `TestServer_ReadOnlyEngine` | `TestServe_ListenFailureReleasesEngine` | — ³ | `TestServer_TwoClientsWriteOneKey` |

1. There is no closed state before `Open` returns, and the hint readers run only inside `Open`.
2. `Open` has no read-only mode of its own: a store refusal during recovery fails `Open` (an exhausted ID space is `ErrCorrupt`; a failed fsync of a registered file is `ErrIO`), which these tests check.
3. The operation reads no stored bytes (`Put`, `Delete`, `Close`), or the binary passes them through to the engine, whose rows cover them.
4. The operation takes no argument (`Compact`, `CompactStep`, `Close`), or its only input is a file on disk, which the "Damaged bytes" column covers.
5. Readers run only inside `Open`, before the engine has a read-only state.
6. The compaction hint and the segment hint share one reader and one replay path (`replayHint`, `readHintEntries`, `storage.ReadHint`); the two-condition case (a rejected hint and a torn newest segment) is tested for the segment kind. For the compaction kind the newest file in replay order is always a segment, so the torn tail and the rejected hint are always in different files, as in the segment test. Not duplicated.

**Cells the early-final table had as "missing" or "partly"**, and where they stand now: `Open` invalid argument (messages checked since G12), `Delete` lower layer (fsync, directory sync and truncate through `Delete` since G12), `Compact`/`CompactStep` damaged bytes (G12; this review adds the case where a trusted hint hides the damage from `Open`), `CompactStep` and `Close` read-only (G12), server closed, read-only and two clients (G12 and G13), server lower layer and damaged bytes for `GET` (this review), hint reader two failures (footnote 6).

## C. Mutation review

**Result: test efficacy 93.77% (617 killed, 41 lived), above the 90% of DD 3.5. Every survivor of that run is classified: 9 equivalent, 32 defensible, no real gap. The run's "not covered" list held 2 real gaps, both now closed. The verification run (93.62%, 616 killed, 42 lived) let one more mutant live, G8's `Shutdown` gap. Its kill depended on timing; the test was then fixed so that it kills it every time (below).**

- **The run.** A fresh `make mutate` with 2 workers on a clean export of `36b51d7`; it took 3 h 29 min. `MUTATION.md` is rewritten as the record of that one run, with the commit hash and the counts (66 not covered, 56 timed out, 0 not viable). It keys every mutant by file, mutation type and source text, not line number.
- **Survivors.** All 41 are mutants G8 already classified. I checked the source text at each line again. Two of G8's 43 were killed in this run, among them the one real gap G8 left open: `Shutdown` closing a connection it had just woken.
- **That gap was not closed by this run (found by the verification run, since fixed).** The Verification Command's own `make mutate` (4 workers, 1 h 8 min) let that `Shutdown` mutant live. Applied by hand and run alone, `TestServer_ShutdownWaitsForRunningCommand` killed it in 10 of 10 runs, so the kill depended on scheduling. The test waited only for `Serve` to return, which happens before `Shutdown` reaches its connection loop. If `Shutdown` was descheduled there, the `+OK` the test expects got out before the mutant closed the connection.
  - **Fix:** the server gained a test-only hook, `Options.onWoken`, in the style of the existing `onConnDone`. It runs once `Shutdown` has woken every connection, and the test releases the blocked command only after it.
  - **Result:** the test passes 200 of 200 runs clean. With the mutant it fails 800 of 800 runs (eight copies at once, beside an engine test load). Details are in `MUTATION.md`, "The verification run".
- **The segment hints of G11** left no survivor.
- **Real gaps.** Gremlins listed two conditions of the hint writer's outcome `switch` (`engine/segment_hints.go`) as "not covered". Applied by hand, both **survived the whole suite**: they only change which log line the writer writes. The writer has no caller to return an error to, so that log line is the only report DD 2.2.3.4 asks for. Closed by:
  - `TestSegmentHint_WriterLogsOnlyFailures` *(new)*: a written hint, and a hint abandoned on cancel, log nothing;
  - `TestFault_SegmentHintWriter` *(changed)*: every failed call now logs the warning, and a failed fsync logs the read-only error.

  Both mutants, applied again, now fail both tests.
- **The other "not covered" mutants** are `switch` cases tests do run, and constant declarations. They are mapped to their tests in `MUTATION.md`. The one new `switch` case since G8, `case code == codeIO:` in `replyError`, was applied by hand and `TestDispatch_EngineErrors` kills it.

## D. Combinations of two conditions

Six scenarios that combine two conditions which the suite tested only one at a time, each now a deterministic test on SimFS. None found a bug.

| Test | Condition 1 | Condition 2 | Checks |
| :--- | :--- | :--- | :--- |
| `TestCrash_RejectedSegmentHintAndTornNewestSegment` | a segment hint that fails its CRC | a torn tail in the newest segment, then a power loss after recovery | the hint is removed and rewritten, the segment scanned, the tail cut and synced (DD 2.4.4, 2.4.5, 2.4.6) |
| `TestCrash_StepAfterRestartThenPowerLoss` (`interval`, `never`) | a process crash and recovery | a step over unsynced writes, more writes, then a power loss | recovery made run 1 durable, the step's barrier made the pre-step writes durable, only post-step writes are lost (DD 2.7.1, 2.5.7) |
| `TestCrash_SegmentDroppedWhileItsHintIsRenamedThenPowerLoss` | a full merge drops a segment while its hint is being renamed | a power loss undoes the writer's unsynced removal of that hint | the orphan hint comes back and recovery removes it; nothing is trusted from it (DD 2.2.3.5, 2.4.2) |
| `TestCompact_TrustedSegmentHintHidesDamageUntilMerge` | a flipped value byte in a hinted sealed segment | `Open` trusts the hint, then a full merge | `Open` succeeds, `Get` and the merge report `ErrCorrupt`, no output is left, the engine stays writable (DD 2.4.6, 2.3.2.4) |
| `TestFault_SegmentHintFsyncThenMerges` | the background hint writer's fsync fails (read-only with no caller) | `CompactStep`, `Compact` and `Close` | both merges are `ErrReadOnly` with no file call, `Close` is nil, the next `Open` writes every hint (DD 2.2.3.4, 2.7.3) |
| `TestServer_GetReadFailureAndDamageThroughTheEngine` | a failed disk read under `GET` | then a damaged stored value, through TCP to the real engine | `io_error` then the value; then `corrupt`; the connection stays open (DD 2.3.3.4, 2.3.2.4) |

The roadmap's example of a group-commit batch that spans a roll with a failed sync is already `TestFault_CommitRollSealFsyncFailsMidBatch`, and a hint write stopped by `Close` is `TestSegmentHint_CloseStopsTheWriter`; the third test above pairs that cancellation's sibling (a merge, not `Close`, taking the segment away) with a power loss.

## E. Claims checked against a run

Each claim was checked against code or a fresh run on this branch. "Fixed" means the document was wrong and is now corrected.

### README.md

| Claim | Check | Result |
| :--- | :--- | :--- |
| Design doc is "v1.3" | DD header says 1.4 | **fixed** → v1.4 |
| Hints save "about 10–15%" of startup | BENCHMARKS: 16% (compaction hint), 11% (segment hints); this review's run: 10% and 12% | **fixed** → 10–16% |
| "DD 3.6 maps every rule of the design to the test that checks it" | Every numbered DD §2 clause is now cited by a test (directly, or through its parent or a sub-clause); before this review, GET steps DD 2.3.2.1–2.3.2.3 were not | **reworded and backed by a test**: the table is generated from test comments, and `TestDocs_TraceabilityTableMatchesTests` fails when it drifts; `TestEngine_GetIsOneReadOfTheRecord` *(new)* covers DD 2.3.2.1–2.3.2.3 |
| Error codes `no_space` … `internal` | `internal/server/commands.go` constants | holds |
| `INFO` fields | `dispatcher.info` | holds (7 fields, same names) |
| Shutdown lets commands finish "up to 5 s" | `shutdownGrace = 5 * time.Second` | holds |
| Inline requests split on spaces and tabs | `isBlank` in `resp.go` | holds |
| Flag table and defaults | `TestDocs_ArchitectureFlagsMatchParseConfig`, `TestParseConfig_Defaults` | holds |
| "about 117 bytes per 16-byte key" | BENCHMARKS: 116.6 B per key | holds (BENCHMARKS number, not re-measured) |
| Mutation efficacy "above 90%" | this review's run: 93.77%; the verification run: 93.62% (part C) | holds |
| `MUTATION.md` link: "every surviving mutant explained" | `MUTATION.md` rewritten for this run, 41 of 41 classified; the verification run's extra survivor is explained there too | holds |

### DD 3.5 (testing metrics)

| Target | Measured on this branch | Result |
| :--- | :--- | :--- |
| Total coverage > 85% | 88.8% by `make cover` (per-package profile: `cmd/tinycask` and the test-only `vfstest` count without the tests of other packages); 98.5% of `internal/...` with `-coverpkg=./internal/...` | met |
| Storage, recovery and compactor ≥ 90% | storage 98.0%, engine (recovery) 98.8%, compactor 95.5% (`go test -cover`) | met |
| Every fault point executed | The 22 blocks of `internal/` that no test runs (merged profile) are assertions, impossible paths and cancellation guards; none is a call into `vfs.FS`. One cancellation guard (`WriteSegmentHint` after its scan) is now covered by `TestStore_SegmentHintOfAnEmptySegmentCanceled` *(new)* | met |
| Mutation efficacy ≥ 90%, every survivor classified | 93.77% (verification run 93.62%); every survivor of both runs classified; 2 gaps from the "not covered" list closed; the `Shutdown` mutant the verification run let live is now killed every time (part C) | met |

### ARCHITECTURE §12–§14

- **§12 flags.** Every row matches `parseConfig`; `TestDocs_ArchitectureFlagsMatchParseConfig` enforces it.
- **§13 testing architecture.** These exist as described:
  - the helpers `writeDataFile`, `buildMultiSegment`, `snapshot`, `damages`, `testOptions`, `reopen`, `checkCounters` and `checkReplayBothWays`;
  - DD 3.4 properties 1–10, each cited by a test;
  - `testdata/rapid/` with three saved cases, and the four fuzz targets with their corpora;
  - CI jobs for `-race`, the date-based seed, `make fuzz FUZZTIME=30s` and `make mutate MUTATE_WORKERS=4`.
- **§14 limits.** The startup and `CompactMaxBytes` statements agree with BENCHMARKS and with DD 2.5.8. "Hints save only about 10–15%" fits the measured 10–16% closely enough to leave. "Roughly 48 bytes plus key per live key" for the merge's pending list was not re-measured.
- **Not fixed: ARCHITECTURE.md's first line** says the design doc is "(v1.3)"; it is 1.4. ARCHITECTURE.md is outside G14's file list and is edited only when the user asks, so this is left for the user.

### Core size

DD 4.4 asks for at least 3,000 lines of core code:
- **3,186 lines** by the DD 4.4 `cloc` command;
- **3,112 lines** by the reviewer's stricter count, which also leaves out `storage/errors.go` and `engine/stats.go`.

### BENCHMARKS.md

I re-ran `make bench BENCH_HEAVY_TIME=1x` on the same machine as G9/G11 after the mutation run (an idle CPU). The heavy benchmarks ran once here, not three or ten times, so the comparison is a check of direction and rough size. It does not replace the recorded numbers. Every target verdict in BENCHMARKS.md still holds, and BENCHMARKS.md is not changed.

| Claim (BENCHMARKS) | Recorded | This run | Result |
| :--- | :--- | :--- | :--- |
| GET P99 ≤ 1 ms, ≥ 20,000 ops/s | 0.029 ms, 851,700 | 0.027 ms, 878,474 | holds |
| PUT P99 ≤ 4 ms, ≥ 12,000 ops/s | 1.39 ms, 231,106 | 0.45 ms, 301,083 | holds |
| Mixed P99 ≤ 3 ms, ≥ 15,000 ops/s | 0.52 ms, 628,708 | 0.50 ms, 658,153 | holds |
| Mixed during compaction P99 ≤ 5 ms, ≥ 10,000 ops/s | 0.69 ms, 507,520 | 0.67 ms, 553,093 | holds |
| Drop under compaction ≤ 35–40% | −28% | −21% (701k → 553k) | holds |
| Group commit "23×" one fsync per write | 5,280 vs 227 ops/s, 0.039 fsyncs per PUT | 5,178 vs 233 ops/s (22×), 0.039 | holds |
| Compaction hint `Open` 16% faster | 318 vs 378 ms | 312 vs 346 ms (10%) | direction holds; the size varies run to run |
| Segment hints `Open` 11% faster, 2× target **not met** | 322 vs 362 ms | 310 vs 351 ms (12%) | holds (still not met) |
| Steps write half as much per reclaimed byte | 0.48 vs 0.95 | 0.45 vs 0.81 | holds (55%) |
| Step peak extra disk ≤ `CompactMaxBytes` (50 MiB) | 8.9 MiB | 10.9 MiB | holds |
| Steps reclaim 82% of a full merge | 84.4 / 102.6 MiB | 99.7 / 127.3 MiB (78%) | holds roughly |
| Heap 116.6 B per key, 111.2 MiB for 1M keys | 116.6 B, 111.2 MiB | 116.6 B, 111.2 MiB | holds |

The end-to-end numbers (`make bench-e2e`, `redis-benchmark`) were not re-run.

### Release

The release tag is left to the user, as the roadmap says.
