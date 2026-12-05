package storage

import (
	"cmp"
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

// SealedFiles returns every sealed file in the set (every file but the
// active segment) in replay order, by ascending interval (DD 2.1, Storage
// item 8; ARCHITECTURE §6).
//
// Intervals overlap only between a compaction's Register and its Drop,
// when the output and its window are both in the set; ties are then
// broken by Hi and ID so the order is still deterministic.
func (s *Store) SealedFiles() []FileName {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var names []FileName
	for _, seg := range s.segs {
		if seg != s.active && seg.sealed.Load() {
			names = append(names, seg.name)
		}
	}
	slices.SortFunc(names, func(a, b FileName) int {
		ia, ib := a.Interval(), b.Interval()
		return cmp.Or(cmp.Compare(ia.Lo, ib.Lo), cmp.Compare(ia.Hi, ib.Hi), cmp.Compare(a.ID, b.ID))
	})
	return names
}

// SealedIDs returns the IDs of SealedFiles, in the same replay order.
func (s *Store) SealedIDs() []uint32 {
	names := s.SealedFiles()
	ids := make([]uint32, len(names))
	for i, n := range names {
		ids[i] = n.ID
	}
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

// CompactOutput is a compaction output being written: compact_<lo>_<hi>_<id>.tmp
// until Commit renames it to compact_<lo>_<hi>_<id>.data (ARCHITECTURE §5.5
// steps 2–3). Not safe for concurrent use; one compactor owns it. Every
// exit path ends in a successful Commit or in Abort.
type CompactOutput struct {
	s     *Store
	name  FileName // the .data file Commit produces
	tmp   string   // path of the .tmp
	final string   // path of the .data
	f     vfs.File
	size  int64

	closed  bool // f is closed
	failed  bool // an Append failed; only Abort is left
	renamed bool // the rename happened: the file is no longer ours to remove
	aborted bool
}

// CreateCompactOutput creates the .tmp of compaction output name, a
// KindCompact name whose interval is the window's (DD 2.5.2). Its ID must
// be free (DD 2.5.1) and may be above the active segment's, since a step
// does not roll (DD 2.1, Storage item 8). No directory sync: until the
// rename the file may vanish in a crash, and recovery deletes a stray .tmp
// anyway (DD 2.4.2).
func (s *Store) CreateCompactOutput(name FileName) (*CompactOutput, error) {
	if name.Kind != KindCompact {
		return nil, fmt.Errorf("storage: compaction output %s is of kind %v", name, name.Kind)
	}
	if err := s.writable(); err != nil {
		return nil, err
	}
	if err := s.checkAdd(name.ID, addOutput, nil); err != nil {
		return nil, err
	}
	tmp := filepath.Join(s.dir, name.WithKind(KindCompactTmp).String())
	f, err := s.fsys.Create(tmp)
	if err != nil {
		return nil, fmt.Errorf("storage: create %s: %w", tmp, err)
	}
	return &CompactOutput{s: s, name: name, tmp: tmp, final: filepath.Join(s.dir, name.String()), f: f}, nil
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

// Name returns the file Commit produces, compact_<lo>_<hi>_<id>.data, for
// Register.
func (o *CompactOutput) Name() FileName { return o.name }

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
	tmp := filepath.Join(o.s.dir, o.name.WithKind(KindHintTmp).String())
	f, err := o.s.fsys.Create(tmp)
	if err != nil {
		// Create made nothing to clean up.
		return fmt.Errorf("storage: create %s: %w", tmp, err)
	}
	data := w.Finish(o.name, o.size)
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
	final := filepath.Join(o.s.dir, o.name.WithKind(KindHint).String())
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

// removeHint deletes the hint of output data; a missing hint is fine, since
// a merge may have finished without one (DD 2.5.4). The caller syncs the
// directory.
func (s *Store) removeHint(data FileName) error {
	path := filepath.Join(s.dir, data.WithKind(KindHint).String())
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
