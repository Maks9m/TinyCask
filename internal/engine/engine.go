package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/Maks9m/TinyCask/internal/index"
	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs"
)

const (
	lockFileName          = "LOCK" // held for the engine's lifetime
	firstSegmentID uint32 = 1      // active segment ID in an empty dir
	// maxGetAttempts bounds Get retries when a compaction drops the file
	// between lookup and read (ARCHITECTURE §5.2).
	maxGetAttempts = 3
)

// Engine is the embedded key-value store (ARCHITECTURE §10). Safe for
// concurrent use; never retains the caller's slices.
type Engine struct {
	dir    string
	opts   Options
	lock   io.Closer
	store  *storage.Store
	keydir *index.KeyDir

	// closed is one-way and set under mu. Read-only has no engine flag: it
	// is the store's state, read through Store.Writable (ARCHITECTURE §6).
	closed atomic.Bool
	// closeOnce runs Close's body once; concurrent callers wait for it.
	closeOnce sync.Once

	// liveBytes: size of records KeyDir points at; only applyLocked changes it.
	// diskBytes: size of all data files (changes with appends). Written under mu.
	liveBytes atomic.Int64
	diskBytes atomic.Int64

	// bgCancel stops the sync ticker goroutine; bg waits for it (ARCHITECTURE §6).
	// Set by Open, used only by Close.
	bgCancel context.CancelFunc
	bg       sync.WaitGroup

	// compacting is the single-flight flag of Compact (ARCHITECTURE §5.5).
	compacting atomic.Bool
	// compactions counts running merges so Close can wait for them. Add
	// happens under mu while closed is false, so never after Close's Wait.
	compactions sync.WaitGroup
	// completedCompactions counts merges that returned success, manual or
	// automatic (Stats.Compactions).
	completedCompactions atomic.Uint64

	// queueMu guards the commit queue (ARCHITECTURE §5.1). A leaf: held
	// only to push or pop, never while taking another lock.
	queueMu sync.Mutex
	queue   []*request

	// mu is the writer lock (DD 2.3.1.5): a commit batch (appends, its fsync
	// and the matching KeyDir updates), rolls, the start of a compaction,
	// Close. Order: mu → KeyDir → Store (DD 2.6).
	mu sync.Mutex
	// files holds every data file's counters (DD 2.5). Guarded by mu; Open
	// fills it before the engine is shared (ARCHITECTURE §6).
	files counterSet
	// nextID is the next free file ID for a roll or a compaction output
	// (reserveIDLocked). uint64, so "none left" is representable. Guarded
	// by mu; Open sets it.
	nextID uint64
	// stopCompaction cancels the running merge; nil when none runs. Guarded
	// by mu, so Close cancels it in the same critical section that sets
	// closed (ARCHITECTURE §5.7 step 1).
	stopCompaction context.CancelFunc
}

// Open opens the engine on dir (created if needed): takes LOCK, replays data
// files into KeyDir (ARCHITECTURE §5.4) and creates a new active segment.
//
// Only a torn tail (DD 2.4.4) in the newest seg_ file is cut and synced. Any
// other early stop, or a malformed data-file name, fails with ErrCorrupt and
// leaves the directory as it was.
//
// Errors: an invalid Options value (not an engine sentinel, DD 2.3.3.4);
// ErrLocked if another engine holds dir; ErrCorrupt for damage that is not a
// torn tail or an untrustworthy directory; ErrReadOnly if an fsync left the
// store refusing writes; ErrNoSpace if the device is full; ErrCorrupt
// wrapping any other I/O error (DD 2.3.3.4).
func Open(fsys vfs.FS, dir string, opts Options) (*Engine, error) {
	opts, err := opts.withDefaults()
	if err != nil {
		return nil, err
	}
	if err = createDir(fsys, dir); err != nil {
		return nil, translate(err)
	}
	lock, err := fsys.Lock(filepath.Join(dir, lockFileName))
	if err != nil {
		return nil, translate(fmt.Errorf("engine: lock %s: %w", dir, err))
	}
	e := &Engine{
		dir:    dir,
		opts:   opts,
		lock:   lock,
		store:  storage.NewStore(fsys, dir),
		keydir: index.New(),
		files:  make(counterSet),
	}
	if err = e.recover(fsys); err != nil {
		// Translate before the cleanup, which cannot change what failed.
		return nil, errors.Join(e.translateWrite(err), e.store.Close(), e.releaseLock())
	}
	e.startBackground()
	return e, nil
}

// Put stores value under key through the commit path (ARCHITECTURE §5.1).
// It is the only operation that checks MaxKeySize and MaxValueSize
// (DD 2.8.2). Under SyncAlways it returns after the batch's fsync.
//
// Errors, in precedence order (DD 2.3.3.2): ErrClosed; ErrInvalidKey,
// ErrKeyTooLarge, ErrValueTooLarge; ErrReadOnly (the store refuses writes,
// or this write left it so: the outcome is unknown, DD 2.3.3.1); ErrNoSpace
// (rolled back, still writable); ErrCorrupt wrapping any other I/O error of
// a write that was rolled back (DD 2.3.3.4).
func (e *Engine) Put(key, value []byte) error {
	// Fast path; the leader re-checks under the lock for a racing Close.
	if e.closed.Load() {
		return ErrClosed
	}
	if err := checkKey(key); err != nil {
		return err
	}
	if uint64(len(key)) > uint64(e.opts.MaxKeySize) {
		return fmt.Errorf("%w: %d bytes, limit %d", ErrKeyTooLarge, len(key), e.opts.MaxKeySize)
	}
	if uint64(len(value)) > uint64(e.opts.MaxValueSize) {
		return fmt.Errorf("%w: %d bytes, limit %d", ErrValueTooLarge, len(value), e.opts.MaxValueSize)
	}
	ts := e.timestamp()
	frame, err := e.encode(storage.Record{Timestamp: ts, Type: storage.TypePut, Key: key, Value: value})
	if err != nil {
		return err
	}
	return e.commit(&request{
		op:    storage.TypePut,
		key:   key,
		frame: frame,
		// safe: len(value) is bounded by MaxValueSize, a uint32
		entry: index.Entry{ValueSize: uint32(len(value)), Timestamp: ts},
	})
}

// Get returns a copy of key's value (ARCHITECTURE §5.2), without the writer
// lock. It works on a read-only engine.
//
// Errors: ErrClosed; ErrInvalidKey; ErrKeyNotFound; ErrCorrupt if the record
// fails its checks or its file keeps disappearing (DD 2.3.2.5), and wrapping
// a read I/O error (DD 2.3.3.4).
func (e *Engine) Get(key []byte) ([]byte, error) {
	if e.closed.Load() {
		return nil, ErrClosed
	}
	if err := checkKey(key); err != nil {
		return nil, err
	}
	var lastErr error
	for range maxGetAttempts {
		entry, ok := e.keydir.Get(key)
		if !ok {
			return nil, ErrKeyNotFound
		}
		e.opts.afterLookup()
		value, err := e.readValue(key, entry)
		if errors.Is(err, storage.ErrFileNotFound) {
			// A compaction dropped the file after the lookup: look up again.
			lastErr = err
			continue
		}
		return value, err
	}
	// KeyDir keeps pointing at a file that is not there (ARCHITECTURE §8).
	return nil, translate(fmt.Errorf("engine: get: file kept disappearing after %d attempts: %w",
		maxGetAttempts, lastErr))
}

// readValue reads and verifies entry's record with one ReadAt, no KeyDir lock.
func (e *Engine) readValue(key []byte, entry index.Entry) ([]byte, error) {
	off := storage.RecordOffset(entry.ValueOffset, len(key))
	buf, err := e.store.ReadAt(entry.FileID, off, storage.RecordSize(len(key), entry.ValueSize))
	if err != nil {
		if errors.Is(err, storage.ErrFileNotFound) {
			return nil, err
		}
		return nil, translate(fmt.Errorf("engine: get: %w", err))
	}
	rec, err := storage.Decode(buf)
	if err != nil {
		return nil, translate(fmt.Errorf("engine: get: file %d offset %d: %w", entry.FileID, off, err))
	}
	if rec.Type != storage.TypePut || !bytes.Equal(rec.Key, key) {
		return nil, fmt.Errorf("%w: file %d offset %d holds a different record than KeyDir expects",
			ErrCorrupt, entry.FileID, off)
	}
	// Clone so the caller owns just the value, not the whole frame.
	return bytes.Clone(rec.Value), nil
}

// Delete appends a tombstone for key through the commit path (ARCHITECTURE
// §5.3). The leader checks that the key exists under the writer lock; a
// missing key writes nothing.
//
// Errors, in precedence order (DD 2.3.3.2): ErrClosed; ErrInvalidKey;
// ErrReadOnly (as for Put); ErrKeyNotFound; ErrNoSpace (rolled back, still
// writable); ErrCorrupt wrapping any other I/O error of a write that was
// rolled back (DD 2.3.3.4).
func (e *Engine) Delete(key []byte) error {
	if e.closed.Load() {
		return ErrClosed
	}
	if err := checkKey(key); err != nil {
		return err
	}
	frame, err := e.encode(storage.Record{Timestamp: e.timestamp(), Type: storage.TypeDelete, Key: key})
	if err != nil {
		return err
	}
	return e.commit(&request{op: storage.TypeDelete, key: key, frame: frame})
}

// Close stops background work, syncs, closes files and releases LOCK
// (ARCHITECTURE §5.7). Requests still queued, or arriving later, get
// ErrClosed from their leader. Idempotent: a later or concurrent call waits
// for the first to finish, then returns nil. The engine is closed even on
// error, and other methods then return ErrClosed.
//
// Errors: ErrReadOnly if the final fsync failed (writes since the last sync
// may be lost on power loss); ErrCorrupt wrapping a close or unlock I/O
// error (DD 2.3.3.4).
func (e *Engine) Close() error {
	var err error
	first := false
	// Once.Do blocks concurrent callers until the first call returns, so
	// none of them returns while LOCK is still held.
	e.closeOnce.Do(func() {
		first = true
		err = e.close()
	})
	if !first {
		return nil
	}
	return err
}

// close is the one run of Close.
func (e *Engine) close() error {
	// Before taking mu: a background sync may be waiting for it.
	e.stopBackground()
	e.markClosed()
	// Without mu: a stopping merge takes it to finish. No new merge can
	// start, since beginCompaction checks closed under mu.
	e.compactions.Wait()
	e.mu.Lock()
	defer e.mu.Unlock()
	var serr error
	if err := e.store.Close(); err != nil {
		serr = e.translateWrite(fmt.Errorf("engine: close: %w", err))
	}
	return errors.Join(serr, translate(e.releaseLock()))
}

// markClosed sets closed under the writer lock, so a commit leader or a
// starting compaction sees it, and cancels a running merge.
func (e *Engine) markClosed() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopCompaction != nil {
		e.stopCompaction()
	}
	e.closed.Store(true)
}

// checkKey rejects only an empty key: Get and Delete must reach records of
// any size, so they skip the size limits (DD 2.8.2).
func checkKey(key []byte) error {
	if len(key) < storage.MinKeySize {
		return ErrInvalidKey
	}
	return nil
}

// encode builds the frame outside the writer lock. The key is pre-checked, so
// an error here is a bug; it still leaves as an engine error (DD 2.3.3.4).
func (e *Engine) encode(r storage.Record) ([]byte, error) {
	frame, err := storage.Encode(r)
	if err != nil {
		return nil, translate(fmt.Errorf("engine: encode: %w", err))
	}
	return frame, nil
}

// timestamp returns Unix ns. Informational only (DD 2.1, KeyDir), so a pre-1970
// wraparound is harmless.
func (e *Engine) timestamp() uint64 {
	return uint64(e.opts.Now().UnixNano())
}

// createDir creates dir and any missing parents, then syncs the parent of
// every directory it created so the new entries survive a power loss
// (DD 2.4.1, DD 2.7.2). An existing dir is left alone.
func createDir(fsys vfs.FS, dir string) error {
	var created []string
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		_, err := fsys.List(d)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("engine: create directory %s: %w", dir, err)
		}
		created = append(created, d)
		if parent := filepath.Dir(d); parent == d {
			break // a missing root: nothing above it to sync
		}
	}
	if len(created) == 0 {
		return nil
	}
	if err := fsys.MkdirAll(dir); err != nil {
		return fmt.Errorf("engine: create directory %s: %w", dir, err)
	}
	for _, d := range created {
		if parent := filepath.Dir(d); parent != d {
			if err := fsys.SyncDir(parent); err != nil {
				return fmt.Errorf("engine: sync directory %s after creating %s: %w", parent, d, err)
			}
		}
	}
	return nil
}

func (e *Engine) releaseLock() error {
	if err := e.lock.Close(); err != nil {
		return fmt.Errorf("engine: release lock: %w", err)
	}
	return nil
}
