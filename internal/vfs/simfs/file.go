package simfs

import (
	"io"
	"io/fs"

	"github.com/Maks9m/TinyCask/internal/vfs"
)

// file is an open handle. It holds the inode, not the name, so it survives
// Rename and Remove.
type file struct {
	fs     *SimFS
	name   string // for errors and the log only
	ino    *inode
	gen    uint64 // generation at open; Restart kills older handles
	closed bool   // guarded by fs.mu
}

var _ vfs.File = (*file)(nil)

// begin runs op's hook, takes fs.mu and returns ErrCrashed (crash/restart
// since open) or fs.ErrClosed, or nil. It does not count op for FailNth. On
// nil the caller holds fs.mu and must release it; on an error it is released.
func (f *file) begin(op Op, errOp string) error {
	f.fs.runHook(op, f.name)
	f.fs.mu.Lock()
	err := f.fs.handleAlive(f.gen)
	if err == nil && f.closed {
		err = fs.ErrClosed
	}
	if err != nil {
		f.fs.mu.Unlock()
		return pathErr(errOp, f.name, err)
	}
	return nil
}

// Write appends p, visible at once but unsynced until Sync. A quota, tear or
// partial FailNth may cut it short; the bytes that land are kept and counted.
func (f *file) Write(p []byte) (int, error) {
	if err := f.begin(OpWrite, "write"); err != nil {
		return 0, err
	}
	defer f.fs.mu.Unlock()
	want, failErr := len(p), error(nil)
	if flt, ok := f.fs.inject(OpWrite); ok {
		want, failErr = min(flt.partial, len(p)), flt.err
	}
	n, stop := f.fs.admitWrite(want)
	f.ino.data = append(f.ino.data, p[:n]...)
	f.fs.flt.written += int64(n)
	if n > 0 {
		f.fs.record(OpWrite, f.name)
	}
	if stop == nil {
		stop = failErr
	}
	if stop != nil {
		return n, pathErr("write", f.name, stop)
	}
	return n, nil
}

// ReadAt reads at off, synced or not. Like os.File, a short read returns
// unwrapped io.EOF. A partial FailNth returns its prefix with the error.
func (f *file) ReadAt(p []byte, off int64) (int, error) {
	if err := f.begin(OpReadAt, "read"); err != nil {
		return 0, err
	}
	defer f.fs.mu.Unlock()
	flt, fired := f.fs.inject(OpReadAt)
	if fired {
		p = p[:min(flt.partial, len(p))]
	}
	if off < 0 {
		return 0, pathErr("readat", f.name, errNegativeOffset)
	}
	n, err := f.read(p, off)
	switch {
	case !fired:
		return n, err
	case flt.err != nil:
		return n, pathErr("read", f.name, flt.err)
	default:
		return n, nil // a short read with no error (FailNthPartial, nil err)
	}
}

// read copies data at off into p. Caller holds fs.mu.
func (f *file) read(p []byte, off int64) (int, error) {
	size := int64(len(f.ino.data))
	if off >= size {
		if len(p) == 0 {
			return 0, nil
		}
		return 0, io.EOF
	}
	n := copy(p, f.ino.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// Close releases the handle; again gives fs.ErrClosed, after a crash
// ErrCrashed. An injected failure still releases it, as close(2) does.
func (f *file) Close() error {
	if err := f.begin(OpClose, "close"); err != nil {
		return err
	}
	defer f.fs.mu.Unlock()
	f.closed = true
	f.fs.record(OpClose, f.name)
	if err := f.fs.injectErr(OpClose); err != nil {
		return pathErr("close", f.name, err)
	}
	return nil
}

// Sync marks all current bytes durable. An injected failure changes nothing.
func (f *file) Sync() error {
	if err := f.begin(OpSync, "sync"); err != nil {
		return err
	}
	defer f.fs.mu.Unlock()
	if err := f.fs.injectErr(OpSync); err != nil {
		return pathErr("sync", f.name, err)
	}
	f.ino.synced = int64(len(f.ino.data))
	f.fs.record(OpSync, f.name)
	return nil
}

// Truncate cuts or zero-extends to size, like ftruncate. Synced length is
// capped at size; extension bytes are unsynced. Simplification: a cut is
// durable at once (no power loss brings the cut bytes back).
func (f *file) Truncate(size int64) error {
	if err := f.begin(OpTruncate, "truncate"); err != nil {
		return err
	}
	defer f.fs.mu.Unlock()
	if err := f.fs.injectErr(OpTruncate); err != nil {
		return pathErr("truncate", f.name, err)
	}
	if size < 0 {
		return pathErr("truncate", f.name, errNegativeSize)
	}
	cur := int64(len(f.ino.data))
	if size <= cur {
		f.ino.data = f.ino.data[:size]
	} else {
		f.ino.data = append(f.ino.data, make([]byte, size-cur)...)
	}
	f.ino.synced = min(f.ino.synced, size)
	f.fs.record(OpTruncate, f.name)
	return nil
}

// Size returns the current length, including unsynced bytes.
func (f *file) Size() (int64, error) {
	if err := f.begin(OpSize, "stat"); err != nil {
		return 0, err
	}
	defer f.fs.mu.Unlock()
	if err := f.fs.injectErr(OpSize); err != nil {
		return 0, pathErr("stat", f.name, err)
	}
	return int64(len(f.ino.data)), nil
}

// lockHandle releases an inode's lock on Close. It is not a File, so FailNth
// does not reach it.
type lockHandle struct {
	fs     *SimFS
	name   string // for error messages only
	ino    *inode
	gen    uint64 // generation at lock time; Restart releases the lock
	closed bool   // guarded by fs.mu
}

// Close releases the lock; again gives fs.ErrClosed. After Restart it gives
// ErrCrashed (Restart already released the lock).
func (l *lockHandle) Close() error {
	l.fs.mu.Lock()
	defer l.fs.mu.Unlock()
	if err := l.fs.handleAlive(l.gen); err != nil {
		return pathErr("close", l.name, err)
	}
	if l.closed {
		return pathErr("close", l.name, fs.ErrClosed)
	}
	l.closed = true
	l.ino.locked = false
	return nil
}
