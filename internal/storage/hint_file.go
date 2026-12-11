package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"

	"github.com/Maks9m/TinyCask/internal/vfs"
)

// Writing hint files to disk (ARCHITECTURE §3.2): the one writer that
// compaction outputs (DD 2.5.4) and sealed segments (DD 2.2.3) share, and
// the segment hint builder. The layout is in hint.go, the reader in
// hint_read.go.

// writeHintFile writes the hint of data file data, dataSize bytes long:
// the .hint.tmp gets the whole file in one Write, then Sync, Close, Rename
// to .hint, SyncDir. The hint is synced before the rename so a power loss
// never leaves a renamed but partial hint (DD 2.7.2).
//
// The hint is optional. A failed Sync or SyncDir damages the Store
// (DD 2.7.3); any other failure removes the .hint.tmp and leaves the Store
// as it was. Either way the error is returned; Store.Writable tells the two
// apart.
func (s *Store) writeHintFile(data FileName, dataSize int64, w *HintWriter) error {
	tmpName, ok := data.HintTmp()
	if !ok {
		return fmt.Errorf("storage: %s of kind %v has no hint file", data, data.Kind)
	}
	finalName, _ := data.Hint()
	if err := s.writable(); err != nil {
		return err
	}
	tmp := filepath.Join(s.dir, tmpName.String())
	f, err := s.fsys.Create(tmp)
	if err != nil {
		// Create made nothing to clean up.
		return fmt.Errorf("storage: create %s: %w", tmp, err)
	}
	buf := w.Finish(data, dataSize)
	n, err := f.Write(buf)
	if err == nil && n != len(buf) {
		err = io.ErrShortWrite
	}
	if err != nil {
		err = fmt.Errorf("storage: write %d bytes to %s (wrote %d): %w", len(buf), tmp, n, err)
		return errors.Join(err, s.discardHint(f, tmp))
	}
	if err := f.Sync(); err != nil {
		s.damaged.Store(true)
		err = fmt.Errorf("%w: sync %s: %w", ErrStoreDamaged, tmp, err)
		return errors.Join(err, s.discardHint(f, tmp))
	}
	if err := f.Close(); err != nil {
		err = fmt.Errorf("storage: close %s: %w", tmp, err)
		return errors.Join(err, s.discardHint(nil, tmp))
	}
	final := filepath.Join(s.dir, finalName.String())
	if err := s.fsys.Rename(tmp, final); err != nil {
		err = fmt.Errorf("storage: rename %s to %s: %w", tmp, final, err)
		return errors.Join(err, s.discardHint(nil, tmp))
	}
	return s.syncDir()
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

// removeHint deletes the hint of data file data; a missing hint is fine,
// since a merge may finish without one (DD 2.5.4) and a segment may not
// have one yet (DD 2.2.3). The caller syncs the directory if it must.
func (s *Store) removeHint(data FileName) error {
	hint, ok := data.Hint()
	if !ok {
		return nil
	}
	path := filepath.Join(s.dir, hint.String())
	if err := s.fsys.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("storage: remove %s: %w", path, err)
	}
	return nil
}

// WriteSegmentHint writes seg_<id>.hint for sealed segment id (DD 2.2.3).
// The engine's background hint writer calls it, never under a lock of the
// engine.
//
// It reads the segment from offset 0 through the set, as recovery would,
// and checks every record (DD 2.2.3.2): the hint describes the bytes on
// disk, not memory. A record that fails its checks gives ErrCorrupt and no
// hint. ctx is checked between records; a canceled ctx writes nothing.
//
// The hint is written by writeHintFile, with its failure rules (DD
// 2.2.3.4). If a merge drops the segment meanwhile, the scan fails with
// ErrFileNotFound, or the finished hint is removed again so it never
// outlives its data file (DD 2.2.3.5): Drop removes the file from the set
// before it deletes the hint, so either Drop or this check sees the hint.
func (s *Store) WriteSegmentHint(ctx context.Context, id uint32) error {
	name := FileName{Kind: KindSegment, ID: id}
	sc, size, err := s.segmentScanner(name)
	if err != nil {
		return err
	}
	var w HintWriter
	for sc.Next() {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("storage: hint for %s: %w", name, err)
		}
		rec := sc.Record()
		err := w.Add(HintEntry{
			Key:       rec.Key,
			Timestamp: rec.Timestamp,
			Type:      rec.Type,
			// safe: the scanner checked the value against the file size,
			// and a ValSize field is a uint32
			ValueSize:   uint32(len(rec.Value)),
			ValueOffset: sc.ValueOffset(),
		})
		if err != nil {
			return fmt.Errorf("storage: hint for %s: %w", name, err)
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("storage: hint for %s: %w", name, err)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("storage: hint for %s: %w", name, err)
	}
	if err := s.writeHintFile(name, size, &w); err != nil {
		return err
	}
	if s.holds(name) {
		return nil
	}
	// No directory sync: if this remove is lost, recovery removes a hint
	// without its data file (DD 2.4.2).
	if err := s.removeHint(name); err != nil {
		return err
	}
	return fmt.Errorf("%w: %s was dropped while its hint was written", ErrFileNotFound, name)
}

// segmentScanner returns a Scanner over sealed segment name and its size.
// Unlike NewFileScanner it insists on a segment: an output has its hint
// from the compactor (DD 2.5.4).
func (s *Store) segmentScanner(name FileName) (*Scanner, int64, error) {
	if !s.holds(name) {
		return nil, 0, fmt.Errorf("%w: segment %s", ErrFileNotFound, name)
	}
	return s.NewFileScanner(name.ID, ScanOptions{})
}

// holds reports whether the set has a file of exactly this name.
func (s *Store) holds(name FileName) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	seg, ok := s.segs[name.ID]
	return ok && seg.name == name
}
