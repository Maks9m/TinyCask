package vfs

import "io"

// FS is the file-system abstraction for all disk I/O (ARCHITECTURE §2, R-IO). Names are
// used as given; an implementation adds no root of its own. Missing and
// duplicate files match fs.ErrNotExist and fs.ErrExist under errors.Is.
//
// Every implementation keeps four promises (ARCHITECTURE §11):
//
//  1. A failed Write may have applied a prefix of the bytes; the caller
//     truncates the file back to its old size.
//  2. Size counts bytes written but not yet synced.
//  3. A crash may undo a Create, Rename or Remove that was not followed by
//     SyncDir of its directory.
//  4. MkdirAll does not make the new directory durable; the caller syncs the
//     parent.
type FS interface {
	// Create makes a new empty file for reading and appending; fs.ErrExist if
	// it exists. The new name is durable only after SyncDir (promise 3).
	Create(name string) (File, error)
	// Open opens an existing file for reading and appending; fs.ErrNotExist if missing.
	Open(name string) (File, error)
	// Remove deletes a file. Open handles keep working. Durable only after
	// SyncDir (promise 3).
	Remove(name string) error
	// Rename atomically moves oldName to newName, replacing it. Open handles
	// keep working. Durable only after SyncDir (promise 3).
	Rename(oldName, newName string) error
	// List returns the sorted base names in dir.
	List(dir string) ([]string, error)
	// MkdirAll creates dir and missing parents; no error if it exists. The new
	// directories are durable only after SyncDir of each parent (promise 4).
	MkdirAll(dir string) error
	// SyncDir makes creates, renames and removes in dir durable.
	SyncDir(dir string) error
	// Lock takes an exclusive lock on name, creating it if needed. ErrLocked if
	// already held; closing the result releases it.
	Lock(name string) (io.Closer, error)
}

// File is an open file. Write always appends (even after Truncate); reads are
// positional, so there is no file offset. A failed Write may have applied a
// prefix of p (FS promise 1).
type File interface {
	io.Writer
	io.ReaderAt
	io.Closer
	// Sync flushes contents to stable storage.
	Sync() error
	// Truncate cuts the file to size bytes.
	Truncate(size int64) error
	// Size returns the current length in bytes, synced or not (FS promise 2).
	Size() (int64, error)
}
