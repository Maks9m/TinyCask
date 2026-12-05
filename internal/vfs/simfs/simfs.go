package simfs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"sync"

	"github.com/Maks9m/TinyCask/internal/vfs"
)

// Errors where OSFS would return an errno with no portable fs.Err* equivalent.
var (
	errIsDir          = errors.New("simfs: is a directory")
	errNotDir         = errors.New("simfs: not a directory")
	errDirNotEmpty    = errors.New("simfs: directory not empty")
	errRemoveRoot     = errors.New("simfs: cannot remove a root directory")
	errNegativeOffset = errors.New("simfs: negative offset")
	errNegativeSize   = errors.New("simfs: negative size")
)

// SimFS is an in-memory vfs.FS that behaves like OSFS: names map to inodes,
// handles survive Rename/Remove, reads see unsynced bytes, and each file
// tracks its synced length. Create, Rename, Remove and MkdirAll stay pending
// until SyncDir of their directory; a power-loss Restart undoes the pending
// ones (ARCHITECTURE §11).
//
// Safe for concurrent use and deterministic (no clock; randomness only from
// an rng the test passes to KeepUnsyncedPrefix).
type SimFS struct {
	// mu guards everything below and all inode/handle state. One lock gives
	// all calls a global order, which fault injection relies on ("the Nth
	// write").
	mu      sync.Mutex
	files   map[string]*inode   // live namespace: cleaned path → file
	dirs    map[string]struct{} // live dirs made by MkdirAll; roots are implicit
	durable namespace           // what a power loss keeps
	flt     faults              // faults, crash state, handle generation, log
}

// namespace is a copy of the directory entries as of each directory's last
// SyncDir.
type namespace struct {
	files map[string]*inode
	dirs  map[string]struct{}
}

// inode is one file's contents, shared by all handles on it.
type inode struct {
	data   []byte
	synced int64 // durable prefix length after the last Sync
	locked bool
}

var _ vfs.FS = (*SimFS)(nil)

// New returns an empty SimFS.
func New() *SimFS {
	return &SimFS{
		files: make(map[string]*inode),
		dirs:  make(map[string]struct{}),
		durable: namespace{
			files: make(map[string]*inode),
			dirs:  make(map[string]struct{}),
		},
		flt: faults{
			nth:   make(map[Op]nthFault),
			hooks: make(map[Op]func(string)),
			quota: NoQuota,
		},
	}
}

// begin runs op's hook, takes s.mu and returns why the call must fail before
// doing anything: a crash or an injected fault. On a nil error the caller
// holds s.mu and must release it; on an error s.mu is already released.
func (s *SimFS) begin(op Op, name string) error {
	s.runHook(op, name)
	s.mu.Lock()
	if err := s.alive(); err != nil {
		s.mu.Unlock()
		return err
	}
	if err := s.injectErr(op); err != nil {
		s.mu.Unlock()
		return err
	}
	return nil
}

// Create makes a new empty file; fs.ErrExist if name exists.
func (s *SimFS) Create(name string) (vfs.File, error) {
	if err := s.begin(OpCreate, name); err != nil {
		return nil, pathErr("open", name, err)
	}
	defer s.mu.Unlock()
	p := filepath.Clean(name)
	if s.isDir(p) || s.files[p] != nil {
		return nil, pathErr("open", name, fs.ErrExist)
	}
	if err := s.checkParent(p); err != nil {
		return nil, pathErr("open", name, err)
	}
	ino := &inode{}
	s.files[p] = ino
	s.record(OpCreate, p)
	return &file{fs: s, name: name, ino: ino, gen: s.flt.gen}, nil
}

// Open opens an existing file; fs.ErrNotExist if missing.
func (s *SimFS) Open(name string) (vfs.File, error) {
	if err := s.begin(OpOpen, name); err != nil {
		return nil, pathErr("open", name, err)
	}
	defer s.mu.Unlock()
	p := filepath.Clean(name)
	ino, err := s.lookupFile(p)
	if err != nil {
		return nil, pathErr("open", name, err)
	}
	s.record(OpOpen, p)
	return &file{fs: s, name: name, ino: ino, gen: s.flt.gen}, nil
}

// Remove deletes a file or an empty directory. Open handles keep working.
func (s *SimFS) Remove(name string) error {
	if err := s.begin(OpRemove, name); err != nil {
		return pathErr("remove", name, err)
	}
	defer s.mu.Unlock()
	p := filepath.Clean(name)
	switch {
	case s.files[p] != nil:
		delete(s.files, p)
	case p == "/" || p == ".":
		return pathErr("remove", name, errRemoveRoot)
	case s.isDir(p):
		if len(s.children(p)) > 0 {
			return pathErr("remove", name, errDirNotEmpty)
		}
		delete(s.dirs, p)
	default:
		return pathErr("remove", name, fs.ErrNotExist)
	}
	s.record(OpRemove, p)
	return nil
}

// Rename atomically moves file oldName to newName, replacing it. Open handles
// keep working. Directories can't be renamed (TinyCask never does).
func (s *SimFS) Rename(oldName, newName string) error {
	if err := s.begin(OpRename, oldName); err != nil {
		return pathErr("rename", oldName, err)
	}
	defer s.mu.Unlock()
	oldP, newP := filepath.Clean(oldName), filepath.Clean(newName)
	ino, err := s.lookupFile(oldP)
	if err != nil {
		return pathErr("rename", oldName, err)
	}
	if s.isDir(newP) {
		return pathErr("rename", newName, errIsDir)
	}
	if err := s.checkParent(newP); err != nil {
		return pathErr("rename", newName, err)
	}
	if oldP == newP {
		return nil
	}
	s.files[newP] = ino
	delete(s.files, oldP)
	s.record(OpRename, oldP, newP)
	return nil
}

// List returns the sorted base names in dir.
func (s *SimFS) List(dir string) ([]string, error) {
	if err := s.begin(OpList, dir); err != nil {
		return nil, pathErr("readdir", dir, err)
	}
	defer s.mu.Unlock()
	p := filepath.Clean(dir)
	if err := s.checkDir(p); err != nil {
		return nil, pathErr("readdir", dir, err)
	}
	names := s.children(p)
	slices.Sort(names)
	return names, nil
}

// MkdirAll creates dir and any missing parents; no error if it exists. The
// new directories are pending until SyncDir of each one's parent.
func (s *SimFS) MkdirAll(dir string) error {
	if err := s.begin(OpMkdirAll, dir); err != nil {
		return pathErr("mkdir", dir, err)
	}
	defer s.mu.Unlock()
	p := filepath.Clean(dir)
	var missing []string
	for !s.isDir(p) {
		if s.files[p] != nil {
			return pathErr("mkdir", p, errNotDir)
		}
		missing = append(missing, p)
		p = filepath.Dir(p)
	}
	for _, d := range slices.Backward(missing) {
		s.dirs[d] = struct{}{}
		s.record(OpMkdirAll, d)
	}
	return nil
}

// SyncDir makes the creates, renames and removes of entries directly inside
// dir durable.
func (s *SimFS) SyncDir(dir string) error {
	if err := s.begin(OpSyncDir, dir); err != nil {
		return pathErr("sync", dir, err)
	}
	defer s.mu.Unlock()
	p := filepath.Clean(dir)
	if err := s.checkDir(p); err != nil {
		return pathErr("sync", dir, err)
	}
	s.syncDir(p)
	s.record(OpSyncDir, p)
	return nil
}

// Lock takes an exclusive lock on name, creating it if needed (vfs.ErrLocked
// if held). Like flock, the lock belongs to the inode; Close releases it.
func (s *SimFS) Lock(name string) (io.Closer, error) {
	if err := s.begin(OpLock, name); err != nil {
		return nil, pathErr("open", name, err)
	}
	defer s.mu.Unlock()
	p := filepath.Clean(name)
	if s.isDir(p) {
		return nil, pathErr("open", name, errIsDir)
	}
	ino := s.files[p]
	if ino == nil {
		if err := s.checkParent(p); err != nil {
			return nil, pathErr("open", name, err)
		}
		ino = &inode{}
		s.files[p] = ino
	}
	if ino.locked {
		return nil, fmt.Errorf("simfs: lock %s: %w", name, vfs.ErrLocked)
	}
	ino.locked = true
	s.record(OpLock, p)
	return &lockHandle{fs: s, name: name, ino: ino, gen: s.flt.gen}, nil
}

// SyncedSize returns name's synced length, i.e. what a power loss would keep.
// Works while crashed, like the fault controls.
func (s *SimFS) SyncedSize(name string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ino, err := s.lookupFile(filepath.Clean(name))
	if err != nil {
		return 0, pathErr("stat", name, err)
	}
	return ino.synced, nil
}

// isDir reports whether p is a dir ("/" and "." always are). Caller holds s.mu.
func (s *SimFS) isDir(p string) bool {
	if p == "/" || p == "." {
		return true
	}
	_, ok := s.dirs[p]
	return ok
}

// checkDir returns nil if p is a directory, else why not. Caller holds s.mu.
func (s *SimFS) checkDir(p string) error {
	switch {
	case s.isDir(p):
		return nil
	case s.files[p] != nil:
		return errNotDir
	default:
		return fs.ErrNotExist
	}
}

// checkParent returns nil if p's parent directory exists. Caller holds s.mu.
func (s *SimFS) checkParent(p string) error {
	return s.checkDir(filepath.Dir(p))
}

// lookupFile returns the inode at p, or why there is none. Caller holds s.mu.
func (s *SimFS) lookupFile(p string) (*inode, error) {
	if ino := s.files[p]; ino != nil {
		return ino, nil
	}
	if s.isDir(p) {
		return nil, errIsDir
	}
	return nil, fs.ErrNotExist
}

// children returns the unsorted base names directly inside dir. Caller holds s.mu.
func (s *SimFS) children(dir string) []string {
	var names []string
	for p := range s.files {
		if p != dir && filepath.Dir(p) == dir {
			names = append(names, filepath.Base(p))
		}
	}
	for p := range s.dirs {
		if p != dir && filepath.Dir(p) == dir {
			names = append(names, filepath.Base(p))
		}
	}
	return names
}

func pathErr(op, name string, err error) error {
	return &fs.PathError{Op: op, Path: name, Err: err}
}
