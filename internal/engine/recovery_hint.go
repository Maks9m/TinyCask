package engine

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/Maks9m/TinyCask/internal/index"
	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs"
)

// hintEntry is one KeyDir entry read from a hint, kept aside until the
// whole hint is trusted.
type hintEntry struct {
	key   []byte
	entry index.Entry
}

// replayHint loads data's KeyDir entries from its hint instead of scanning
// it (ARCHITECTURE §5.4 step 3). It reports whether the hint was used.
//
// The hint is optional and never outweighs its data file (DD 2.5): if any
// trust rule of DD 2.4.6 fails, or the hint cannot be read, it logs a
// warning and returns false, and the caller scans the data file and plans
// the hint's removal. Only an I/O error on the data file itself fails Open.
// Nothing on disk changes here.
func (e *Engine) replayHint(fsys vfs.FS, data, hint storage.FileName) (bool, error) {
	dataSize, err := fileSizeOf(fsys, filepath.Join(e.dir, data.String()))
	if err != nil {
		return false, fmt.Errorf("engine: recover: %w", err)
	}
	path := filepath.Join(e.dir, hint.String())
	entries, err := readHintEntries(fsys, path, data.ID, dataSize)
	if err != nil {
		e.opts.Logger.Warn("engine: hint file rejected, scanning its data file instead",
			"hint", path, "data_file", data.String(), "err", err)
		return false, nil
	}
	// Trusted: apply through the one KeyDir writer (ARCHITECTURE §4).
	for _, he := range entries {
		e.applyLocked(he.key, storage.TypePut, he.entry)
	}
	return true, nil
}

// readHintEntries reads every entry of the hint at path for data file
// dataID. Any failure, a failed Open or Close included, rejects the hint.
func readHintEntries(fsys vfs.FS, path string, dataID uint32, dataSize int64) ([]hintEntry, error) {
	f, err := fsys.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	var entries []hintEntry
	err = storage.ReadHint(f, dataID, dataSize, func(h storage.HintEntry) error {
		entries = append(entries, hintEntry{
			// Clone: the key aliases the reader's buffer.
			key: bytes.Clone(h.Key),
			entry: index.Entry{
				FileID:      dataID,
				ValueSize:   h.ValueSize,
				ValueOffset: h.ValueOffset,
				Timestamp:   h.Timestamp,
			},
		})
		return nil
	})
	if cerr := f.Close(); cerr != nil {
		err = errors.Join(err, fmt.Errorf("close %s: %w", path, cerr))
	}
	if err != nil {
		return nil, err
	}
	return entries, nil
}

// fileSizeOf returns a file's size through a handle opened only for it.
func fileSizeOf(fsys vfs.FS, path string) (int64, error) {
	f, err := fsys.Open(path)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", path, err)
	}
	size, err := f.Size()
	if err != nil {
		err = fmt.Errorf("size of %s: %w", path, err)
	}
	// Opened only for reading: a failed Close loses nothing, but report it.
	if cerr := f.Close(); cerr != nil {
		err = errors.Join(err, fmt.Errorf("close %s: %w", path, cerr))
	}
	return size, err
}
