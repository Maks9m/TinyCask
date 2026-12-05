package storage

import (
	"errors"
	"fmt"
)

// ErrCorrupt reports bytes that are not a valid v1 record (bad header, type,
// length or CRC).
var ErrCorrupt = errors.New("storage: corrupt record")

// ErrInvalidRecord reports that Encode got a record breaking the format rules.
// It is a caller bug: the engine validates keys first.
var ErrInvalidRecord = errors.New("storage: invalid record")

// ErrBadFileName reports a data-file name with a malformed ID. TinyCask never
// writes one, so the directory cannot be trusted (DD 2.1, Storage item 5;
// ARCHITECTURE §3.3).
var ErrBadFileName = errors.New("storage: malformed data file name")

// ErrBadHint reports a hint file that breaks a trust rule of DD 2.4.6 or
// could not be read. The hint is optional, so the caller discards it and
// scans the data file instead (ARCHITECTURE §3.2).
var ErrBadHint = errors.New("storage: hint file not trusted")

// ErrFileNotFound reports a read from, or a drop of, a data file ID (segment
// or compaction output) the Store does not hold. During Get it means a
// compaction won the race: redo the lookup (ARCHITECTURE §5.2).
var ErrFileNotFound = errors.New("storage: data file not found")

// ErrStoreDamaged reports that the Store refuses writes for good: a failed
// truncate, a failed fsync of a file or the directory, or no file ID left
// (DD 2.3.1.7, DD 2.7.3). The engine reads this state through
// Store.Writable and is read-only from then on.
var ErrStoreDamaged = errors.New("storage: store damaged, writes refused")

// ErrNoActiveSegment reports a write on a Store with no active segment yet.
var ErrNoActiveSegment = errors.New("storage: no active segment")

// ErrSegmentOrder reports a file ID that breaks the Store's ordering rules
// (DD 2.1, ARCHITECTURE §3.3): duplicate, active not highest, sealed above
// active, or dropping the active segment.
var ErrSegmentOrder = errors.New("storage: file ID out of order")

// ErrStoreClosed reports a call on a Store after Close.
var ErrStoreClosed = errors.New("storage: store closed")

// ErrConcurrentWrite reports a call to Append, CreateActive or Roll that
// overlapped another one. The engine's writer lock rules this out, so it
// means a caller bug, never a disk problem (ARCHITECTURE §6).
var ErrConcurrentWrite = errors.New("storage: concurrent write call")

// ErrIDsExhausted reports that the active segment already has the highest
// uint32 ID, so there is no segment to roll to. The Store refuses writes
// from then on (DD 2.1, Storage item 7).
var ErrIDsExhausted = errors.New("storage: file IDs exhausted")

// violation names the structure rule a record breaks (DD 2.2.1), shared by
// Encode and Decode. Tests pick damage cases by these names.
type violation string

const (
	violShortHeader    violation = "short header"
	violUnknownType    violation = "unknown record type"
	violEmptyKey       violation = "empty key"
	violTombstoneValue violation = "tombstone with non-zero value size"
	violShortPayload   violation = "short payload"
	violTrailingBytes  violation = "trailing bytes after record"
	violChecksum       violation = "checksum mismatch"
	// violFieldOverflow is Encode-only: a length a uint32 field can't hold.
	violFieldOverflow violation = "size does not fit its field"
)

// recordError is behind ErrCorrupt and ErrInvalidRecord. It keeps the rule
// so tests can check which validation fired without comparing strings.
type recordError struct {
	sentinel error
	rule     violation
	detail   string
}

func (e *recordError) Error() string {
	return fmt.Sprintf("%v: %s (%s)", e.sentinel, e.rule, e.detail)
}

func (e *recordError) Unwrap() error { return e.sentinel }

func corrupt(rule violation, format string, args ...any) error {
	return &recordError{sentinel: ErrCorrupt, rule: rule, detail: fmt.Sprintf(format, args...)}
}

func invalid(rule violation, format string, args ...any) error {
	return &recordError{sentinel: ErrInvalidRecord, rule: rule, detail: fmt.Sprintf(format, args...)}
}
