---
paths:
  - "internal/vfs/**"
---

# VFS and fault-injection rules

## Interface discipline
- `vfs.FS` and `vfs.File` are deliberately tiny (ARCHITECTURE §11). Do not add a method unless a ticket says so; every method must be implemented and conformance-tested for both `OSFS` and `SimFS`.
- This is the only package tree allowed to import `os` file APIs and `syscall`. Platform code goes in `osfs_unix.go` behind a `//go:build unix` tag.
- `File.Write` always appends. `Create` fails if the file exists. `Rename` atomically replaces the target. `List` returns sorted base names.
- Return `fs.ErrNotExist` / `fs.ErrExist` (wrapped) for missing and duplicate files so callers can use `errors.Is`.
- `OSFS` translates `ENOSPC` into `vfs.ErrNoSpace` and a held lock into `vfs.ErrLocked`. No other error translation.
- Both implementations keep the four promises in the `vfs.FS` doc comment (ARCHITECTURE §11):
  1. a failed `Write` may have applied a prefix, and the caller truncates;
  2. `Size` counts unsynced bytes;
  3. a crash may undo a `Create`, `Rename` or `Remove` not followed by `SyncDir`;
  4. `MkdirAll` is not durable until the parent is synced.

## SimFS semantics
- Purely in memory, safe for concurrent use, and fully deterministic: no wall clock, no global `rand`. Randomness comes only from an rng the test passes to `KeepUnsyncedPrefix`.
- Reads see all written bytes immediately, synced or not, exactly like the page cache.
- An open handle keeps working after its file is renamed or removed, as on POSIX.
- Each file tracks its synced length.
- `Create`, `Rename`, `Remove`, `MkdirAll` and a `Lock` that creates its file stay **pending** until `SyncDir` of their directory (DD 3.3 item 5). Entries whose parent directory is not durable do not survive a power loss either.
- Restart modes (DD 3.3 item 4):
  - `Restart(KeepAll)` is a process crash: all bytes and pending directory operations survive, still unsynced and still pending, so a later power loss can undo them.
  - `Restart(LoseUnsynced)` is a power loss: it undoes pending directory operations and cuts every file to its synced length.
  - `Restart(KeepUnsyncedPrefix(rng))` is a power loss that keeps a random prefix of each file's unsynced bytes.
  - After a power loss, what survived counts as synced.
- Documented simplifications:
  - a `Truncate` cut is durable at once;
  - the `io.Closer` returned by `Lock` cannot be failed;
  - the quota frees a removed file's bytes at once.

## Faults (DD 3.3)
1. `FailNth(op, n, err)` fails the n-th call of `op` (n−1 calls are let through) on any of the 14 FS and File methods. The failed call changes nothing, except that `Close` still releases the handle. `FailNthPartial` lets a failing `Write` apply, or a failing `ReadAt` return, a prefix; with a nil error it returns a short count and no error, to test the caller's defence.
2. `TearAt(n)` tears a write at global byte N, applies the prefix, then crashes.
3. `SetQuota`: a write gets the bytes that fit and a short count with `vfs.ErrNoSpace`.
4. Loss of unsynced bytes on a power-loss restart, all of them or a random prefix.
5. Loss of pending directory operations on a power-loss restart.

- After a crash, **every** call on the FS and on every previously opened file returns `simfs.ErrCrashed` until `Restart`. Handles opened before the crash stay dead afterwards.
- A fault fires once and is then cleared, unless the test arms it again. `Disarm(op)` removes it and reports whether it never fired; `Restart` clears all faults and hooks.
- `OnNext(op, hook)` runs a hook once before the next call of `op`, without the FS lock, for deterministic interleavings.
- `Log()` records effective calls in order (namespace changes, `Lock`, `Open`, `Close`, `Write` that applied bytes, `Sync`, `Truncate`) as `"<op> <base>"`. Tests assert fsync order from it. Reads, `List`, `Size` and failed calls are not logged.
- Fault configuration is done through methods on `*SimFS`, never through package globals or environment variables. Storage and engine tests use these methods, not private wrapper doubles.

## Tests
- The conformance suite is a function `RunFSTests(t, newFS func(t) vfs.FS)` invoked for both implementations. New `FS` behaviour is specified there first, including the crash-free half of each `vfs.FS` promise. The crash half is tested in SimFS unit tests.
- `OSFS` tests use `t.TempDir()` only.
- Crash tests chain failures where it matters, for example crash → `Restart(KeepAll)` → reopen → power loss (DD 3.3 scenario 4).
