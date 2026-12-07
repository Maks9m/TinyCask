package engine

import (
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs"
)

// meterFS wraps OSFS and counts what the benchmarks report: every file
// fsync, and the bytes a merge writes (outputs and hints) and removes
// (its inputs and their hints), with the peak of written minus removed,
// the extra disk the merge holds at its worst moment (DD 4.1, DD 4.3).
// Segment appends are not merge writes and are not counted.
type meterFS struct {
	vfs.OSFS
	syncs atomic.Int64

	// mu guards sizes and the merge counters.
	mu sync.Mutex
	// sizes are the merge files written through this FS since resetMerge.
	sizes                  map[string]int64
	written, removed, peak int64
}

var _ vfs.FS = (*meterFS)(nil)

func newMeterFS() *meterFS { return &meterFS{sizes: map[string]int64{}} }

func (m *meterFS) resetMerge() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sizes = map[string]int64{}
	m.written, m.removed, m.peak = 0, 0, 0
}

func (m *meterFS) mergeCounts() (written, removed, peak int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.written, m.removed, m.peak
}

// isMergeFile reports whether name is a compaction output or hint, final
// or temporary.
func isMergeFile(name string) bool {
	f, ok, err := storage.ParseFileName(filepath.Base(name))
	return ok && err == nil && f.Kind != storage.KindSegment
}

func (m *meterFS) Create(name string) (vfs.File, error) {
	f, err := m.OSFS.Create(name)
	if err != nil {
		return nil, err
	}
	return &meterFile{File: f, fs: m, merge: isMergeFile(name), name: name}, nil
}

func (m *meterFS) Open(name string) (vfs.File, error) {
	f, err := m.OSFS.Open(name)
	if err != nil {
		return nil, err
	}
	return &meterFile{File: f, fs: m}, nil
}

func (m *meterFS) Rename(oldName, newName string) error {
	if err := m.OSFS.Rename(oldName, newName); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if n, ok := m.sizes[oldName]; ok {
		delete(m.sizes, oldName)
		m.sizes[newName] = n
	}
	return nil
}

// Remove counts the file's size as removed: from sizes if this FS wrote
// it during the merge, else from the file itself.
func (m *meterFS) Remove(name string) error {
	m.mu.Lock()
	n, ok := m.sizes[name]
	m.mu.Unlock()
	if !ok {
		var err error
		if n, err = fileSizeOf(m.OSFS, name); err != nil {
			return err
		}
	}
	if err := m.OSFS.Remove(name); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sizes, name)
	m.removed += n
	return nil
}

func (m *meterFS) wrote(name string, n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sizes[name] += int64(n)
	m.written += int64(n)
	m.peak = max(m.peak, m.written-m.removed)
}

// meterFile counts its fsyncs and, for a merge file, its writes.
type meterFile struct {
	vfs.File
	fs    *meterFS
	merge bool
	name  string
}

func (f *meterFile) Write(p []byte) (int, error) {
	n, err := f.File.Write(p)
	if f.merge && n > 0 {
		f.fs.wrote(f.name, n)
	}
	return n, err
}

func (f *meterFile) Sync() error {
	f.fs.syncs.Add(1)
	return f.File.Sync()
}
