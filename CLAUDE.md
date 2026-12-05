# TinyCask

Bitcask-style key-value store in Go: append-only log segments, an in-memory KeyDir index, background compaction, and a TCP server speaking a RESP2 subset. Solo university project, built one ticket group at a time.

## Sources of truth

| File | Role | Editable? |
| --- | --- | --- |
| `docs/design-doc.md` | Requirements (Ukrainian, v1.2), every rule numbered `DD x.y` | Only when the user explicitly asks |
| `ARCHITECTURE.md` | How it is built: packages, formats, flows, locks; cites DD clauses | Only when the user explicitly asks |
| `ROADMAP.md` | Ticket groups (G1–G10), each with parts and acceptance criteria | Tick checkboxes only |
| `MIDTERM_FEEDBACK.md` / `MIDTERM_PLAN.md` | Professor's midterm review / decisions taken on it | Plan: when the user asks |

- Before coding, read the group in `ROADMAP.md` and the DD clauses and `ARCHITECTURE.md` sections it names.
- Work on **exactly one ticket group** per session, part by part in the listed order. Do not start the next group unasked. If the user says "continue group Gn from part X", start there.
- **Start every new group on its own branch.** Before any other change:
  1. `git status --short` must be empty and `git branch --show-current` must print `main`.
  2. Run `git switch -c <branch>` with the name in the group's **Branch** line in `ROADMAP.md`.
  3. If you are not on `main`, the tree is dirty, or the branch already exists, stop and ask the user. Don't stash, switch or reset to fix it yourself.

  When continuing a group, only check that its branch is checked out.
- If a group cannot be done without changing the architecture or the design doc, stop and ask. A hook asks the user to confirm any edit to `docs/`, `ARCHITECTURE.md` or `.env`.

## Stack (locked)

- Go **1.27**, module `github.com/Maks9m/TinyCask`
- Runtime code: **standard library only**. Tests may use `github.com/stretchr/testify` and `pgregory.net/rapid` (property-based tests). No other dependency without the user's approval.
- Dev tools: `make`, `golangci-lint` v2, `redis-cli` / `redis-benchmark` (smoke tests and benchmarks), `gremlins` v0.6.0 (mutation testing)
- Targets: macOS and Linux. No Windows code paths.
- No SQL database, no HTTP API, no migrations. "Schema" means the on-disk record and hint formats (DD 2.2, ARCHITECTURE §3).

## Commands

The `Makefile` is created in ticket T1.1; each target wraps the command shown.

| Task | Command | Runs |
| --- | --- | --- |
| Build | `make build` | `go build ./... && go build -o bin/tinycask ./cmd/tinycask` |
| Test | `make test` | `go test -race -count=1 ./...` |
| One test | — | `go test -race -count=1 -run 'TestName' ./internal/engine/` |
| Lint | `make lint` | `golangci-lint run ./...` |
| Vet | — | `go vet ./...` |
| Coverage | `make cover` | `go test -race -coverprofile=coverage.out ./... && go tool cover -func=coverage.out` |
| Fuzz | `make fuzz` | 30 s each: `FuzzDecodeRecord`, `FuzzScanLog`, `FuzzDecodeHint` (`./internal/storage/`), `FuzzParseRequest` (`./internal/server/`) |
| Mutate | `make mutate` | `gremlins unleash -i --workers $(MUTATE_WORKERS) --timeout-coefficient 40 -E 'internal/vfs/' -E 'cmd/' .` (`MUTATE_WORKERS` defaults to 1 to keep the laptop cool; CI passes 4) |
| Bench | `make bench` | `go test -run '^$' -bench . -benchmem ./internal/engine/` |
| Run | `make run` | `go run ./cmd/tinycask -dir ./data` |
| Everything | `make check` | build + vet + lint + test |
| Migrate | n/a | there is no database |

Smoke test against a running server: `redis-cli -p 6380 PING`.

## Package map

`cmd/tinycask` → `internal/server` → `internal/engine` → `internal/{compactor,index,storage}` → `internal/vfs` (+ `internal/vfs/simfs` and `internal/vfs/vfstest` for tests). The full import table is ARCHITECTURE §2; imports outside it are bugs.

## Architectural invariants

A working checklist. Each item names the clause that owns the rule: **DD x.y** is `docs/design-doc.md` (behaviour), **§n** is `ARCHITECTURE.md` (implementation). Code comments, tests and lint messages cite that clause, **never these list numbers**.

1. **All disk I/O goes through `vfs.FS`.** No `os` file calls, `syscall` or `io/ioutil` outside `internal/vfs/osfs*.go`. (§2 R-IO)
2. **One writer lock covers the append and the matching KeyDir update**, through the single commit path. They are never split across two critical sections. (DD 2.3.1.5, §5.1)
3. **Lock order: writer → KeyDir → Store.** Never the reverse. Never do I/O while holding `KeyDir.mu`. `queueMu` is a leaf. (DD 2.6, §6)
4. **Records are never changed once written, and are ordered by `(FileID, offset)`.** Nothing is rewritten in place; timestamps never decide ordering. (DD 2.1, DD 2.2.1)
5. **The record format is v1 and frozen** (21-byte header, little-endian, CRC32-IEEE; structure + CRC only, no size limits). The golden tests must not be regenerated to make a change pass. (DD 2.2.1)
6. **A `compact_<M>.data` file supersedes every data file with ID < M**, and a compaction always merges all sealed files. A hint is never trusted over its data file. (DD 2.4.2, DD 2.4.6, DD 2.5)
7. **Sealed ⇒ synced; sync before trust:** fsync a file before marking it sealed (roll and every file registered at `Open`), a compaction output and hint before renaming them, and the directory after create/rename/delete. (DD 2.7.2, §6)
8. **A failed append is truncated away; a failed truncate or fsync makes the store refuse writes**, and the engine reads that one flag. Never continue writing after either. (DD 2.3.1.7, DD 2.7.3, §6)
9. **Only a torn tail (search rule) in the newest `seg_` file is cut.** Any other early stop fails `Open` with `ErrCorrupt`, and nothing on disk changes before every file is classified. (DD 2.4.4, DD 2.4.5)
10. **Never trust lengths read from disk or network.** Check disk lengths against the bytes actually in the file, and network lengths against the parser limits, before allocating. Size limits apply only to `Put`. (DD 2.2.1, DD 2.8.2, §9)
11. **Every goroutine has an owner** that cancels it via `context` and waits for it via `sync.WaitGroup`. (§6)

## Prohibited

- `panic`, `log.Fatal` or `os.Exit` outside `cmd/tinycask/main.go`
- Ignored errors (`_ = f.Close()` on a write path, unchecked `Sync`, bare `err` shadowing that drops an error)
- Comparing errors by string; use `errors.Is` / `errors.As`
- `time.Sleep` to wait for another goroutine, in code or in tests
- Package-level mutable state, `init()` with side effects, `interface{}`/`any` in the engine's public API
- Userspace write buffering (`bufio.Writer`) on segment files
- Importing `simfs` or `vfstest` from non-test files
- New third-party dependencies, new packages, or new top-level directories not listed in ARCHITECTURE §2
- Features listed as out of scope in ARCHITECTURE §14 (TTL, scans, `MSET`/batches, incremental compaction, auth, metrics…)
- Weakening, skipping or deleting a failing test to get green; `//nolint` without a reason comment
- `git commit` and `git push`, always: the user does both by hand (a hook blocks them). No branch changes unless the user asks. The one standing exception is creating the group's branch at the start of a group (see "Sources of truth"). Never switch to another existing branch, merge, rebase, or delete a branch.

## Hooks you will meet

- After every `Edit`/`Write` of a `.go` file, `gofmt -w` runs on it. Do not spend effort on formatting; re-read a file before editing it again if the hook reports it changed.
- When you finish a turn, `go build ./... && go vet ./...` runs; a failure is returned to you to fix.
- `git commit` and `git push` are blocked in every form. Do not look for a way around it; end the group with a suggested commit message instead.
- `rm -rf` and `git reset --hard` are blocked. If one is truly needed, tell the user the exact command to run.

## Definition of Done (verify every item before saying a group is finished)

1. Every acceptance criterion of every part of the group is met, and its **Verification Command** exits 0. Paste the command and its final output lines.
2. `make check` passes: build, `go vet`, `golangci-lint` (zero findings) and `go test -race -count=1 ./...`.
3. New behaviour has tests, including the failure paths (injected write/sync errors where the code touches disk). A test that checks a DD rule cites its clause in a comment.
4. No invariant above is violated and no prohibited pattern was introduced.
5. No changes outside the group's **Files/Packages Touched** list, except trivial fixes you call out explicitly.
6. Exported identifiers have doc comments; no TODOs left without a group ID.
7. The group's checkbox in `ROADMAP.md` is ticked.
8. Your final message states plainly what was done, what was **not** done, and anything you could not verify.

If any item fails, the group is not done: say so and show the failing output. If the session stops mid-group, say which parts are finished so the next session can continue from the next part.

## Subagents (`.claude/agents/`)

Run the closing chain **once per group**, after the last part, not after each part: `fault-test-writer` (missing failure-path tests; only if the group touches disk code) → `invariant-reviewer` (fix every blocking finding) → `dod-verifier` (its verdict goes in your final message).

- `invariant-reviewer`: read-only review of the diff against the invariants, prohibited list and ARCHITECTURE.
- `fault-test-writer`: writes `TestFault_`/`TestCrash_` tests on SimFS; edits only `_test.go` and `testdata/`; reports bugs instead of fixing them.
- `dod-verifier`: runs the Verification Command and `make check`, checks every DoD item and acceptance criterion; never fixes.
- `code-explainer`: on request, explains code line by line for the defense (Go concepts, the "why", likely examiner questions).

## Conventions worth knowing up front

- The user commits. Close each group (or each finished part, if the session stops mid-group) by proposing a message in the form `G<n>: <imperative summary>`.
- Sizes are `int64` bytes; file IDs are `uint32`; offsets are `int64`.
- Time comes from an injectable clock on the engine options, so tests are deterministic.
- Randomised tests take a seed, log it, and can be re-run with `-seed`.
- Tests shrink limits (for example 4 KiB segments) instead of writing megabytes.

<!-- claude-reflect: learned rules (saved from the band; edit freely) -->
## Learned rules
- Conserve usage limits: use Sonnet or Haiku for subagents instead of Opus where possible, and spawn fewer subagents.
<!-- end claude-reflect -->
