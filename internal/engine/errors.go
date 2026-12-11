package engine

import (
	"errors"
	"fmt"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs"
)

// ErrKeyNotFound reports a Get or Delete of a key that has no live value.
var ErrKeyNotFound = errors.New("engine: key not found")

// ErrInvalidKey reports an empty key.
var ErrInvalidKey = errors.New("engine: invalid key")

// ErrKeyTooLarge reports a key longer than Options.MaxKeySize.
var ErrKeyTooLarge = errors.New("engine: key too large")

// ErrValueTooLarge reports a value longer than Options.MaxValueSize.
var ErrValueTooLarge = errors.New("engine: value too large")

// ErrNoSpace reports a full device or quota. The write was rolled back; the
// engine stays writable.
var ErrNoSpace = errors.New("engine: no space left on device")

// ErrIO reports a failed system call whose data was never checked, such as
// a disk I/O error, a denied permission or a data directory that cannot be
// created. It is also every lower-layer failure that no other engine error
// names (DD 2.3.3.4). A failed write was rolled back and the engine stays
// writable; the cause is in the chain.
var ErrIO = errors.New("engine: I/O error")

// ErrReadOnly reports that the store refuses writes: a failed truncate, a
// failed fsync of a file or the directory, or no file ID left (DD 2.3.1.7,
// DD 2.7.3, DD 2.1). Returned by the write that caused it, whose outcome is
// then unknown (DD 2.3.3.1), and by every later write. Reads still work;
// only a restart makes the engine writable again.
var ErrReadOnly = errors.New("engine: read-only")

// ErrClosed reports a call after Close.
var ErrClosed = errors.New("engine: closed")

// ErrCorrupt reports bytes on disk that failed validation: a record (CRC,
// header or key), or a directory that cannot be trusted, such as a malformed
// file name or overlapping intervals (DD 2.3.3.4). A failed system call is
// ErrIO instead. The cause is in the chain.
var ErrCorrupt = errors.New("engine: corrupt data")

// ErrLocked reports that another engine holds the data directory's LOCK.
var ErrLocked = errors.New("engine: data directory is locked")

// ErrCompactionRunning reports a compaction request while one is in progress.
var ErrCompactionRunning = errors.New("engine: compaction already running")

// Translation at the engine boundary (ARCHITECTURE §8) has two stages:
//
//  1. structural: if the store refuses writes after a write operation, the
//     error is ErrReadOnly wrapping the cause, whatever the cause was
//     (DD 2.3.3.3). No table order can make "no space" win.
//  2. otherwise one table maps the cause; anything it does not name becomes
//     ErrIO (DD 2.3.3.4).
//
// ErrClosed wins over both (DD 2.3.3.2). The original error stays in the
// chain. Reads use stage 2 only: a read-only engine still serves them.

// translateWrite translates the error of an operation that may write:
// Put, Delete, Open, Close and the interval sync.
func (e *Engine) translateWrite(err error) error {
	return translateAt(err, e.store.Writable())
}

// translateAt is the two-stage translation, given whether the store took
// writes once the operation was over.
func translateAt(err error, writable bool) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrClosed), errors.Is(err, ErrReadOnly):
		return err
	case errors.Is(err, storage.ErrStoreClosed):
		return translate(err)
	case !writable:
		return fmt.Errorf("%w: %w", ErrReadOnly, err)
	}
	return translate(err)
}

// translate is stage 2: an engine error is returned as it is; otherwise the
// first matching row of the table wins, and an error no row matches (such as
// a rolled-back I/O failure) becomes ErrIO, so no lower-layer error leaves
// the engine on its own (DD 2.3.3.4). A failed system call says nothing
// about the stored bytes, so the fallback is never ErrCorrupt.
func translate(err error) error {
	if err == nil || isEngineError(err) {
		return err
	}
	for _, m := range errorMap() {
		if errors.Is(err, m.from) {
			return fmt.Errorf("%w: %w", m.to, err)
		}
	}
	return fmt.Errorf("%w: %w", ErrIO, err)
}

// engineErrors is every engine sentinel (DD 2.3.3.4, ARCHITECTURE §8). A
// function, not a var, to avoid mutable package state.
func engineErrors() []error {
	return []error{
		ErrKeyNotFound, ErrInvalidKey, ErrKeyTooLarge, ErrValueTooLarge, ErrNoSpace,
		ErrIO, ErrReadOnly, ErrClosed, ErrCorrupt, ErrLocked, ErrCompactionRunning,
	}
}

// isEngineError reports whether err already carries an engine sentinel.
func isEngineError(err error) bool {
	for _, s := range engineErrors() {
		if errors.Is(err, s) {
			return true
		}
	}
	return false
}

type errorMapping struct{ from, to error }

// errorMap is the table of ARCHITECTURE §8. A function, not a var, to avoid
// mutable package state. Store damage is not a row: stage 1 handles it.
func errorMap() []errorMapping {
	return []errorMapping{
		{storage.ErrStoreClosed, ErrClosed},
		{vfs.ErrNoSpace, ErrNoSpace},
		{vfs.ErrLocked, ErrLocked},
		{storage.ErrCorrupt, ErrCorrupt},
		{storage.ErrBadFileName, ErrCorrupt},
		// Only after Get's last retry; the retry loop sees it untranslated.
		{storage.ErrFileNotFound, ErrCorrupt},
	}
}
