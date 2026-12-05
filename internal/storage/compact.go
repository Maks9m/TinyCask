package storage

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"slices"

	"github.com/Maks9m/TinyCask/internal/vfs"
)

// Store support for the compactor (ARCHITECTURE §5.5). The compactor may not
// import vfs (ARCHITECTURE §2), so every file it touches goes through here,
// and a failed fsync damages the Store like any other (DD 2.5.7, DD 2.7.3).

// SealedIDs returns the IDs of every sealed file in the set (every file but
// the active segment), ascending: the inputs of a compaction, which always
// merges all of them (DD 2.5.1).
func (s *Store) SealedIDs() []uint32 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var ids []uint32
	for id, seg := range s.segs {
		if seg != s.active && seg.sealed.Load() {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// NewFileScanner returns a Scanner over sealed file id and the file's size.
// Its reads go through the set, like ReadAt: once Drop or Close removes the
// file they fail with ErrFileNotFound or ErrStoreClosed instead of reading a
// closed handle.
func (s *Store) NewFileScanner(id uint32, opts ScanOptions) (*Scanner, int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, 0, ErrStoreClosed
	}
	seg, ok := s.segs[id]
	if !ok {
		return nil, 0, fmt.Errorf("%w: file %d", ErrFileNotFound, id)
	}
	if seg == s.active || !seg.sealed.Load() {
		return nil, 0, fmt.Errorf("%w: file %d is not sealed", ErrSegmentOrder, id)
	}
	size := seg.size.Load()
	return NewScanner(setReader{s: s, seg: seg}, size, opts), size, nil
}

// setReader reads one file while it is still in the set.
type setReader struct {
	s   *Store
	seg *segment
}

// ReadAt holds Store.mu's read lock across the read, as Store.ReadAt does.
func (r setReader) ReadAt(p []byte, off int64) (int, error) {
	r.s.mu.RLock()
	defer r.s.mu.RUnlock()
	if r.s.closed {
		return 0, ErrStoreClosed
	}
	if cur, ok := r.s.segs[r.seg.name.ID]; !ok || cur != r.seg {
		return 0, fmt.Errorf("%w: file %d", ErrFileNotFound, r.seg.name.ID)
	}
	return r.seg.f.ReadAt(p, off)
}

// CompactOutput is a compaction output being written: compact_<id>.tmp until
// Commit renames it to compact_<id>.data (ARCHITECTURE §5.5 steps 2–3). Not
// safe for concurrent use; one compactor owns it. Every exit path ends in a
// successful Commit or in Abort.
type CompactOutput struct {
	s     *Store
	id    uint32
	tmp   string // path of compact_<id>.tmp
	final string // path of compact_<id>.data
	f     vfs.File
	size  int64

	closed  bool // f is closed
	failed  bool // an Append failed; only Abort is left
	renamed bool // the rename happened: the file is no longer ours to remove
	aborted bool
}

// CreateCompactOutput creates compact_<id>.tmp for a compaction whose output
// gets id. id must be free and below the active segment's (DD 2.5.1). No
// directory sync: until the rename the file may vanish in a crash, and
// recovery deletes a stray .tmp anyway (DD 2.4.2).
func (s *Store) CreateCompactOutput(id uint32) (*CompactOutput, error) {
	if err := s.writable(); err != nil {
		return nil, err
	}
	if err := s.checkAdd(id, addSealed, nil); err != nil {
		return nil, err
	}
	tmp := filepath.Join(s.dir, CompactTmpName(id))
	f, err := s.fsys.Create(tmp)
	if err != nil {
		return nil, fmt.Errorf("storage: create %s: %w", tmp, err)
	}
	return &CompactOutput{s: s, id: id, tmp: tmp, final: filepath.Join(s.dir, CompactName(id)), f: f}, nil
}

// Append writes one encoded record with one Write and returns its offset.
// A failed write is not truncated: the whole file is discarded by Abort
// (DD 2.5.7). vfs.ErrNoSpace stays in the chain.
func (o *CompactOutput) Append(frame []byte) (int64, error) {
	if err := o.usable(); err != nil {
		return 0, err
	}
	if err := o.s.writable(); err != nil {
		return 0, err
	}
	off := o.size
	n, err := o.f.Write(frame)
	if err == nil && n != len(frame) {
		err = io.ErrShortWrite // io.Writer forbids it; never trust it
	}
	if err != nil {
		o.failed = true
		return 0, fmt.Errorf("storage: append %d bytes to %s at %d (wrote %d): %w", len(frame), o.tmp, off, n, err)
	}
	o.size += int64(n)
	return off, nil
}

// Size returns the bytes appended so far.
func (o *CompactOutput) Size() int64 { return o.size }

// Commit makes the output authoritative (DD 2.5.3): Sync, Close, Rename to
// compact_<id>.data, SyncDir. The file is synced before the rename because
// after it the inputs may be deleted (DD 2.7.2).
//
// A failed Sync or SyncDir damages the Store (DD 2.7.3). After any failure
// call Abort: it removes the .tmp unless the rename already happened.
func (o *CompactOutput) Commit() error {
	if err := o.usable(); err != nil {
		return err
	}
	if err := o.s.writable(); err != nil {
		return err
	}
	if err := o.f.Sync(); err != nil {
		o.s.damaged.Store(true)
		return fmt.Errorf("%w: sync %s: %w", ErrStoreDamaged, o.tmp, err)
	}
	o.closed = true
	if err := o.f.Close(); err != nil {
		return fmt.Errorf("storage: close %s: %w", o.tmp, err)
	}
	if err := o.s.fsys.Rename(o.tmp, o.final); err != nil {
		return fmt.Errorf("storage: rename %s to %s: %w", o.tmp, o.final, err)
	}
	o.renamed = true
	return o.s.syncDir()
}

// Name returns the file Commit produces, compact_<id>.data, for Register.
func (o *CompactOutput) Name() FileName { return FileName{Kind: KindCompact, ID: o.id} }

// Abort closes and removes compact_<id>.tmp, unless Commit already renamed
// it (then the file is a finished output and stays). Idempotent. No
// directory sync: a remove lost in a crash leaves a .tmp that recovery
// deletes (DD 2.4.2).
func (o *CompactOutput) Abort() error {
	if o.renamed || o.aborted {
		return nil
	}
	o.aborted = true
	var errs []error
	if !o.closed {
		o.closed = true
		// Nothing written here is kept, so a failed Close loses nothing.
		if err := o.f.Close(); err != nil {
			errs = append(errs, fmt.Errorf("storage: close %s: %w", o.tmp, err))
		}
	}
	if err := o.s.fsys.Remove(o.tmp); err != nil {
		errs = append(errs, fmt.Errorf("storage: remove %s: %w", o.tmp, err))
	}
	return errors.Join(errs...)
}

// WriteHint writes compact_<id>.hint for the committed output (DD 2.5.4,
// ARCHITECTURE §5.5 step 4): compact_<id>.hint.tmp gets the whole file in
// one Write, then Sync, Close, Rename, SyncDir. The hint is synced before
// the rename so a power loss never leaves a renamed but partial hint
// (DD 2.7.2).
//
// The hint is optional. A failed Sync or SyncDir damages the Store
// (DD 2.7.3); any other failure removes the .hint.tmp and leaves the Store
// as it was, so the merge goes on without a hint. Either way the error is
// returned; Store.Writable tells the two apart.
func (o *CompactOutput) WriteHint(w *HintWriter) error {
	if !o.renamed {
		return fmt.Errorf("storage: hint for %s written before the output was committed", o.final)
	}
	if err := o.s.writable(); err != nil {
		return err
	}
	tmp := filepath.Join(o.s.dir, HintTmpName(o.id))
	f, err := o.s.fsys.Create(tmp)
	if err != nil {
		// Create made nothing to clean up.
		return fmt.Errorf("storage: create %s: %w", tmp, err)
	}
	data := w.Finish(o.id, o.size)
	n, err := f.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		err = fmt.Errorf("storage: write %d bytes to %s (wrote %d): %w", len(data), tmp, n, err)
		return errors.Join(err, o.s.discardHint(f, tmp))
	}
	if err := f.Sync(); err != nil {
		o.s.damaged.Store(true)
		err = fmt.Errorf("%w: sync %s: %w", ErrStoreDamaged, tmp, err)
		return errors.Join(err, o.s.discardHint(f, tmp))
	}
	if err := f.Close(); err != nil {
		err = fmt.Errorf("storage: close %s: %w", tmp, err)
		return errors.Join(err, o.s.discardHint(nil, tmp))
	}
	final := filepath.Join(o.s.dir, HintName(o.id))
	if err := o.s.fsys.Rename(tmp, final); err != nil {
		err = fmt.Errorf("storage: rename %s to %s: %w", tmp, final, err)
		return errors.Join(err, o.s.discardHint(nil, tmp))
	}
	return o.s.syncDir()
}

// discardHint closes f (if not nil) and removes the unfinished hint at tmp.
// No directory sync: a remove lost in a crash leaves a .hint.tmp that
// recovery deletes (DD 2.4.2).
func (s *Store) discardHint(f vfs.File, tmp string) error {
	var errs []error
	if f != nil {
		// The hint is being thrown away, so a failed Close loses nothing.
		if err := f.Close(); err != nil {
			errs = append(errs, fmt.Errorf("storage: close %s: %w", tmp, err))
		}
	}
	if err := s.fsys.Remove(tmp); err != nil {
		errs = append(errs, fmt.Errorf("storage: remove %s: %w", tmp, err))
	}
	return errors.Join(errs...)
}

// removeHint deletes compact_<id>.hint; a missing hint is fine, since a
// merge may have finished without one (DD 2.5.4). The caller syncs the
// directory.
func (s *Store) removeHint(id uint32) error {
	path := filepath.Join(s.dir, HintName(id))
	if err := s.fsys.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("storage: remove %s: %w", path, err)
	}
	return nil
}

// usable rejects calls after a failure, Commit or Abort.
func (o *CompactOutput) usable() error {
	if o.failed || o.closed || o.aborted {
		return fmt.Errorf("storage: %s is no longer writable", o.tmp)
	}
	return nil
}
