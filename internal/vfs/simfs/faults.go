package simfs

import (
	"errors"
	"path/filepath"
	"slices"

	"github.com/Maks9m/TinyCask/internal/vfs"
)

// The deterministic faults of DD 3.3 and ARCHITECTURE §11. Tests arm them;
// they fire at a point fixed by SimFS.mu's global call order, never by timing.

// ErrCrashed is returned by every call after a crash, and by handles opened
// before the last Restart.
var ErrCrashed = errors.New("simfs: file system crashed")

// ErrInjected is FailNth's error when given nil.
var ErrInjected = errors.New("simfs: injected fault")

// NoQuota removes the disk quota (default).
const NoQuota int64 = -1

// Op names an operation: what FailNth fails, OnNext hooks and Log records.
type Op string

// Every FS and File method (ARCHITECTURE §11). The value is the word used in
// Log entries.
const (
	OpCreate   Op = "create"
	OpOpen     Op = "open"
	OpRemove   Op = "remove"
	OpRename   Op = "rename"
	OpList     Op = "list"
	OpMkdirAll Op = "mkdir"
	OpSyncDir  Op = "syncdir"
	OpLock     Op = "lock"
	OpWrite    Op = "write"
	OpReadAt   Op = "read"
	OpSync     Op = "sync"
	OpTruncate Op = "truncate"
	OpSize     Op = "size"
	OpClose    Op = "close"
)

// nthFault fires on the call that brings remaining to zero.
type nthFault struct {
	remaining int
	err       error
	partial   int // Write applies, ReadAt returns, this many bytes before err
}

// faults is the armed fault state, guarded by SimFS.mu.
type faults struct {
	nth       map[Op]nthFault
	hooks     map[Op]func(name string)
	quota     int64 // byte limit on named files; NoQuota if none
	tearArmed bool
	tearAt    int64 // global byte count where the tearing write stops
	written   int64 // bytes applied by Write since New, all files
	crashed   bool
	gen       uint64   // bumped by Restart; older handles are dead
	log       []string // effective namespace changes, writes and syncs
}

// FailNth arms a one-shot fault: the nth call of op returns err and changes
// nothing (except Close, which still releases the handle, as close(2) does).
// n-1 calls are let through first, so n is the skip count plus one
// (n<1 means 1). A nil err means ErrInjected. Every call counts, even one
// that would fail on its own, except calls rejected for a crash or a
// dead/closed handle. Re-arming op replaces its fault; Restart and Disarm
// remove it.
func (s *SimFS) FailNth(op Op, n int, err error) {
	if err == nil {
		err = ErrInjected
	}
	s.FailNthPartial(op, n, err, 0)
}

// FailNthPartial is FailNth where the failing Write first applies, or the
// failing ReadAt first returns, up to partial bytes (DD 3.3: a failed write
// may leave a prefix). Other ops ignore partial. Unlike FailNth, a nil err
// is kept: the call returns its short count with no error, which breaks the
// io.Writer/io.ReaderAt contract and tests the caller's defense against it.
func (s *SimFS) FailNthPartial(op Op, n int, err error, partial int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flt.nth[op] = nthFault{remaining: max(n, 1), err: err, partial: max(partial, 0)}
}

// Disarm removes op's fault and reports whether it was still armed, i.e. the
// test's operation finished before reaching the nth call.
func (s *SimFS) Disarm(op Op) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, armed := s.flt.nth[op]
	delete(s.flt.nth, op)
	return armed
}

// OnNext runs hook once, at the start of the next call of op and before that
// call takes the FS lock, so the hook may call the FS. It gets the call's
// path (oldName for Rename, the handle's name for File methods).
func (s *SimFS) OnNext(op Op, hook func(name string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flt.hooks[op] = hook
}

// TearAt arms a one-shot torn write at global byte n (as BytesWritten counts).
// The write crossing n applies bytes up to n, crashes the FS and returns the
// short count with ErrCrashed. If already past n, the next non-empty write
// applies nothing and crashes.
func (s *SimFS) TearAt(n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flt.tearArmed = true
	s.flt.tearAt = n
}

// SetQuota caps the total size of named files; negative (NoQuota) removes it.
// A write that doesn't fit applies what fits and returns vfs.ErrNoSpace.
//
// Simplifications: removing/replacing a file frees its bytes at once even if
// a handle is open (real FSes wait for last close), and writes to such a
// removed file are never charged. Truncate zero-extension isn't charged
// (sparse file). Only Write checks the quota.
func (s *SimFS) SetQuota(limit int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flt.quota = max(limit, NoQuota)
}

// BytesWritten returns bytes applied by Write since New (all files, across
// restarts, including short-write prefixes). Used to pick a TearAt point.
func (s *SimFS) BytesWritten() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.flt.written
}

// Log returns the operation log: one "<op> <base name>" entry per call that
// took effect, in order ("rename <old> <new>" for Rename). It records every
// namespace change, Lock, Open, Close, Write (when bytes landed), Sync and
// Truncate, so tests can assert fsync order. Reads, List and Size are not
// logged. The log survives Restart.
func (s *SimFS) Log() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.flt.log)
}

// Crash makes every call return ErrCrashed until Restart. Contents are kept.
func (s *SimFS) Crash() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flt.crashed = true
}

// Crashed reports whether the FS is crashed and waiting for Restart.
func (s *SimFS) Crashed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.flt.crashed
}

// record appends a log entry for op on the given paths. Caller holds s.mu.
func (s *SimFS) record(op Op, paths ...string) {
	entry := string(op)
	for _, p := range paths {
		entry += " " + filepath.Base(p)
	}
	s.flt.log = append(s.flt.log, entry)
}

// runHook pops and runs op's OnNext hook. Caller must not hold s.mu.
func (s *SimFS) runHook(op Op, name string) {
	s.mu.Lock()
	hook := s.flt.hooks[op]
	delete(s.flt.hooks, op)
	s.mu.Unlock()
	if hook != nil {
		hook(name)
	}
}

// alive returns ErrCrashed while the FS is crashed. Caller holds s.mu.
func (s *SimFS) alive() error {
	if s.flt.crashed {
		return ErrCrashed
	}
	return nil
}

// handleAlive returns ErrCrashed if crashed or gen predates the last Restart.
// Caller holds s.mu.
func (s *SimFS) handleAlive(gen uint64) error {
	if s.flt.crashed || gen != s.flt.gen {
		return ErrCrashed
	}
	return nil
}

// inject counts a call of op and returns (and disarms) its FailNth fault if
// this is the chosen call. Caller holds s.mu.
func (s *SimFS) inject(op Op) (nthFault, bool) {
	f, ok := s.flt.nth[op]
	if !ok {
		return nthFault{}, false
	}
	f.remaining--
	if f.remaining > 0 {
		s.flt.nth[op] = f
		return nthFault{}, false
	}
	delete(s.flt.nth, op)
	return f, true
}

// injectErr is inject for ops that fail without side effects. Caller holds
// s.mu. A fault armed by FailNthPartial with a nil error still fails.
func (s *SimFS) injectErr(op Op) error {
	if f, ok := s.inject(op); ok {
		if f.err == nil {
			return ErrInjected
		}
		return f.err
	}
	return nil
}

// admitWrite returns how many of n bytes land and, if not all, why:
// vfs.ErrNoSpace (quota) or ErrCrashed (tear), whichever cuts first (tear on
// a tie). A firing tear crashes the FS; the caller still applies the prefix.
// Caller holds s.mu.
func (s *SimFS) admitWrite(n int) (int, error) {
	allowed := int64(n)
	var stop error
	if s.flt.quota >= 0 {
		if avail := max(s.flt.quota-s.usedBytes(), 0); avail < allowed {
			allowed, stop = avail, vfs.ErrNoSpace
		}
	}
	if s.flt.tearArmed && n > 0 {
		if cut := max(s.flt.tearAt-s.flt.written, 0); cut < int64(n) && cut <= allowed {
			allowed, stop = cut, ErrCrashed
			s.flt.tearArmed = false
			s.flt.crashed = true
		}
	}
	return int(allowed), stop
}

// usedBytes returns the total size of named files. Caller holds s.mu.
func (s *SimFS) usedBytes() int64 {
	var used int64
	for _, ino := range s.files {
		used += int64(len(ino.data))
	}
	return used
}
