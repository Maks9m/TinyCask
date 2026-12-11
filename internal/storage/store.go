package storage

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/Maks9m/TinyCask/internal/vfs"
)

// Store is the set of open data files in one directory, keyed by file ID: at
// most one active segment (takes appends) plus sealed files that are only read.
//
// Concurrency (ARCHITECTURE §6):
//   - Append, CreateActive, Roll: one at a time (the engine's writer lock).
//     writeMu enforces it: an overlapping call returns ErrConcurrentWrite
//     instead of handing out a duplicate offset.
//   - ReadAt, Register, Drop, SyncActive, Active, DiskBytes, FileCounts,
//     Writable, ExhaustIDs: safe concurrently with every method. A ReadAt
//     racing Close returns its bytes or ErrStoreClosed, never a read on a
//     closed file.
//
// After a failed truncate, a failed fsync of a file or the directory, or
// running out of IDs, the Store is damaged: it refuses writes for good with
// ErrStoreDamaged (DD 2.3.1.7, DD 2.7.3); reads still work. Writable is the
// one place that state is read (ARCHITECTURE §6, "Read-only has one owner").
type Store struct {
	fsys vfs.FS
	dir  string

	damaged atomic.Bool // one-way

	// writeMu serializes Append, CreateActive and Roll. Taken with TryLock
	// and held across their I/O.
	writeMu sync.Mutex

	// mu protects the set. RLock is held across ReadAt so a file can't be
	// closed under a reader; Lock only while editing the map, never during I/O.
	mu     sync.RWMutex
	segs   map[uint32]*segment
	active *segment // also in segs; nil until CreateActive
	closed bool
	// finalSegments and finalFiles are FileCounts at Close.
	finalSegments, finalFiles int
}

// NewStore returns an empty Store for dir without touching any files.
func NewStore(fsys vfs.FS, dir string) *Store {
	return &Store{
		fsys: fsys,
		dir:  dir,
		segs: make(map[uint32]*segment),
	}
}

// CreateActive creates seg_<id>.data as the active segment and syncs the
// directory. id must be above every file in the set and the file must not
// exist. A failed directory sync damages the Store.
func (s *Store) CreateActive(id uint32) error {
	unlock, err := s.lockWrite()
	if err != nil {
		return err
	}
	defer unlock()
	if err = s.writable(); err != nil {
		return err
	}
	if err = s.checkAdd(id, addActive, nil); err != nil {
		return err
	}
	seg, err := createSegment(s.fsys, s.dir, FileName{Kind: KindSegment, ID: id})
	if err != nil {
		return err
	}
	if err = s.install(seg, addActive, nil); err != nil {
		return errors.Join(err, s.discard(seg))
	}
	return s.syncDir()
}

// Register opens an existing file (old segment or compaction output), seals
// it (Sync, then mark sealed) and adds it for reading. Its ID must be free.
// A segment must be below the active one; a compaction output may have any
// free ID, also one above the active segment's, because its place in replay
// order is its interval (DD 2.1, Storage item 8). The Sync makes every byte
// recovery replayed durable before writes start (DD 2.4.5, DD 2.7.2); if it
// fails the Store is damaged.
func (s *Store) Register(name FileName) error {
	if !name.Readable() {
		return fmt.Errorf("storage: register %s: kind %v holds no readable records", name, name.Kind)
	}
	mode := sealedMode(name)
	if err := s.checkAdd(name.ID, mode, nil); err != nil {
		return err
	}
	seg, err := openSegment(s.fsys, s.dir, name)
	if err != nil {
		return err
	}
	if err := s.seal(seg, nil); err != nil {
		// Nothing was written through seg, so closing it cannot lose data.
		return errors.Join(err, seg.close())
	}
	if err := s.install(seg, mode, nil); err != nil {
		return errors.Join(err, seg.close())
	}
	return nil
}

// Append writes an encoded record to the active segment with one Write and
// returns where it landed. An overlapping Append, CreateActive or Roll
// returns ErrConcurrentWrite (see Store).
//
// A failed write is truncated away and the Store stays writable; if the
// truncate fails, the Store is damaged. vfs.ErrNoSpace stays in the chain.
func (s *Store) Append(frame []byte) (fileID uint32, offset int64, err error) {
	unlock, err := s.lockWrite()
	if err != nil {
		return 0, 0, err
	}
	defer unlock()
	if err = s.writable(); err != nil {
		return 0, 0, err
	}
	seg, err := s.activeSegment()
	if err != nil {
		return 0, 0, err
	}
	off, err := seg.append(frame)
	if err != nil {
		if errors.Is(err, ErrStoreDamaged) {
			s.damaged.Store(true)
		}
		return 0, 0, err
	}
	return seg.name.ID, off, nil
}

// ReadAt reads exactly n bytes at offset from fileID in one positional read;
// completed appends are visible at once. Unknown or dropped file:
// ErrFileNotFound. A range outside the file is ErrCorrupt, rejected before
// allocating; no size limit applies (DD 2.2.1).
//
// Safe concurrently with Close: Close detaches the set under Store.mu before
// closing any file, so a ReadAt either finishes first or returns
// ErrStoreClosed (ARCHITECTURE §5.7).
func (s *Store) ReadAt(fileID uint32, offset, n int64) ([]byte, error) {
	if n < 1 {
		return nil, fmt.Errorf("%w: read of %d bytes from file %d", ErrCorrupt, n, fileID)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, ErrStoreClosed
	}
	seg, ok := s.segs[fileID]
	if !ok {
		return nil, fmt.Errorf("%w: file %d", ErrFileNotFound, fileID)
	}
	return seg.readAt(offset, n)
}

// Roll seals the active segment and makes seg_<nextID>.data active
// (ARCHITECTURE §5.6): sync current, create next, mark current sealed,
// install, sync dir. Serialized with Append and CreateActive (see Store).
//
// The next file never exists before the current one is durable, so a power
// loss cannot leave a torn tail in a file that is no longer the newest
// (DD 2.4.4, DD 2.7.2). A failed sync damages the Store. A failed create
// leaves the current segment synced, unsealed, active and writable.
//
// If the active segment already has ID math.MaxUint32 there is no next ID:
// Roll returns ErrIDsExhausted, whatever nextID is, and damages the Store
// (DD 2.1, Storage item 7). The segment stays active and readable.
func (s *Store) Roll(nextID uint32) error {
	unlock, err := s.lockWrite()
	if err != nil {
		return err
	}
	defer unlock()
	if err = s.writable(); err != nil {
		return err
	}
	cur, err := s.activeSegment()
	if err != nil {
		return err
	}
	if cur.name.ID == math.MaxUint32 {
		s.damaged.Store(true)
		return fmt.Errorf("%w: %w: no ID above active segment %d", ErrStoreDamaged, ErrIDsExhausted, cur.name.ID)
	}
	if err = s.checkAdd(nextID, addRoll, cur); err != nil {
		return err
	}
	var next *segment
	err = s.seal(cur, func() error {
		var cerr error
		next, cerr = createSegment(s.fsys, s.dir, FileName{Kind: KindSegment, ID: nextID})
		return cerr
	})
	if err != nil {
		return err
	}
	if err = s.install(next, addRoll, cur); err != nil {
		// cur is sealed but still active: no segment takes appends any more.
		s.damaged.Store(true)
		return errors.Join(fmt.Errorf("%w: roll: %w", ErrStoreDamaged, err), s.discard(next))
	}
	return s.syncDir()
}

// seal is the Store's one sealing operation and the only code that sets the
// flag (ARCHITECTURE §6): Sync, then mark sealed, so a sealed file is always
// a synced one (DD 2.7.2). A failed Sync damages the Store; fsync is never
// retried.
//
// between, if not nil, runs after the Sync and before the mark; if it fails
// the file stays unsealed. Roll creates the next segment there.
func (s *Store) seal(seg *segment, between func() error) error {
	if err := seg.sync(); err != nil {
		s.damaged.Store(true)
		return fmt.Errorf("%w: seal: %w", ErrStoreDamaged, err)
	}
	if between != nil {
		if err := between(); err != nil {
			return err
		}
	}
	seg.sealed.Store(true)
	return nil
}

// Drop removes sealed files from the set, then closes, deletes and syncs the
// dir. Leaving the set before closing means a concurrent ReadAt either
// finishes or gets ErrFileNotFound (ARCHITECTURE §6).
//
// A dropped file loses its hint file too, if it has one: an output's
// (DD 2.5.6) or a segment's (DD 2.2.3.5). The order of the deletes does not
// matter: recovery removes a hint without its data file and a data file
// that a committed output supersedes (DD 2.4.2), so no crash point leaves
// a hint trusted for a file that is gone.
//
// All IDs are checked first; an unknown or active ID changes nothing. After
// that, close/remove errors are joined; a failed dir sync damages the Store.
func (s *Store) Drop(ids []uint32) error {
	dropped, err := s.detach(ids)
	if err != nil || len(dropped) == 0 {
		return err
	}
	var errs []error
	for _, seg := range dropped {
		errs = append(errs, seg.close(), s.removeHint(seg.name))
		if err := s.fsys.Remove(seg.path); err != nil {
			errs = append(errs, fmt.Errorf("storage: remove %s: %w", seg.path, err))
		}
	}
	errs = append(errs, s.syncDir())
	return errors.Join(errs...)
}

// SyncActive fsyncs the active segment. A failure damages the Store; fsync is
// never retried (ARCHITECTURE §7).
//
// Store.mu isn't held during the fsync, so Roll+Drop may seal and close the
// segment first. That error is ignored: Roll already synced it.
func (s *Store) SyncActive() error {
	if err := s.writable(); err != nil {
		return err
	}
	seg, err := s.activeSegment()
	if err != nil {
		return err
	}
	if err := seg.sync(); err != nil {
		if seg.sealed.Load() {
			return nil
		}
		s.damaged.Store(true)
		return fmt.Errorf("%w: %w", ErrStoreDamaged, err)
	}
	return nil
}

// Active returns the active segment's ID and size; ok is false if none.
func (s *Store) Active() (id uint32, size int64, ok bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.active == nil {
		return 0, 0, false
	}
	return s.active.name.ID, s.active.size.Load(), true
}

// ExhaustIDs records that the engine has no uint32 ID left for a roll or a
// compaction output: the Store refuses writes from now on and the returned
// error wraps ErrStoreDamaged and ErrIDsExhausted (DD 2.1, Storage item 7).
// The engine owns the ID counter; this keeps the read-only flag inside the
// Store (ARCHITECTURE §6).
func (s *Store) ExhaustIDs() error {
	s.damaged.Store(true)
	return fmt.Errorf("%w: %w", ErrStoreDamaged, ErrIDsExhausted)
}

// Damage makes the Store refuse writes because of err, a failure found
// outside the Store that leaves the files in memory and on disk
// disagreeing: a merge that fails after its output is committed, so the
// output supersedes its window on disk but not in the set (DD 2.5.7). Only
// a reopen, whose recovery applies the disk's rules, brings them back in
// step. It returns err wrapped with ErrStoreDamaged.
func (s *Store) Damage(err error) error {
	s.damaged.Store(true)
	return fmt.Errorf("%w: %w", ErrStoreDamaged, err)
}

// Writable reports whether the Store still accepts writes, i.e. it is not
// damaged. It is the only read-only state in TinyCask: the engine has no flag
// of its own (ARCHITECTURE §6). Close does not change it.
func (s *Store) Writable() bool {
	return !s.damaged.Load()
}

// FileCounts returns how many files the set holds: segments (seg_ files,
// active included) and data files (segments plus compaction outputs). After
// Close it keeps reporting the final set.
func (s *Store) FileCounts() (segments, dataFiles int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return s.finalSegments, s.finalFiles
	}
	return s.countLocked()
}

// countLocked counts the set for FileCounts. s.mu must be held.
func (s *Store) countLocked() (segments, dataFiles int) {
	for _, seg := range s.segs {
		if seg.name.Kind == KindSegment {
			segments++
		}
	}
	return segments, len(s.segs)
}

// lockWrite takes writeMu without waiting and returns its unlock. An overlap
// is a caller bug, reported as ErrConcurrentWrite (ARCHITECTURE §6).
func (s *Store) lockWrite() (unlock func(), err error) {
	if !s.writeMu.TryLock() {
		return nil, ErrConcurrentWrite
	}
	return s.writeMu.Unlock, nil
}

// DiskBytes returns the total size of all files in the set (the final set
// after Close).
func (s *Store) DiskBytes() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var total int64
	for _, seg := range s.segs {
		total += seg.size.Load()
	}
	return total
}

// Close syncs the active segment (unless damaged) and closes all files. Later
// calls return ErrStoreClosed; a second Close returns nil. FileCounts keeps
// reporting the set as it was.
func (s *Store) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.finalSegments, s.finalFiles = s.countLocked()
	segs, active := s.segs, s.active
	s.segs, s.active = nil, nil
	s.mu.Unlock()

	var errs []error
	if active != nil && !s.damaged.Load() {
		if err := active.sync(); err != nil {
			s.damaged.Store(true)
			errs = append(errs, fmt.Errorf("%w: %w", ErrStoreDamaged, err))
		}
	}
	for _, id := range slices.Sorted(maps.Keys(segs)) {
		errs = append(errs, segs[id].close())
	}
	return errors.Join(errs...)
}

// addMode is the rule a new file must satisfy to join the set.
type addMode uint8

const (
	addActive addMode = iota + 1 // first active segment
	addRoll                      // next active segment, replacing cur
	addSealed                    // sealed segment below the active one
	addOutput                    // compaction output: any free ID (DD 2.1, Storage item 8)
)

// sealedMode is the rule a file joining the set as sealed must satisfy.
func sealedMode(name FileName) addMode {
	if name.Kind == KindCompact {
		return addOutput
	}
	return addSealed
}

// writable returns why the Store can't take writes, or nil.
func (s *Store) writable() error {
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		return ErrStoreClosed
	}
	if s.damaged.Load() {
		return ErrStoreDamaged
	}
	return nil
}

func (s *Store) activeSegment() (*segment, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, ErrStoreClosed
	}
	if s.active == nil {
		return nil, ErrNoActiveSegment
	}
	return s.active, nil
}

// checkAdd checks ordering before any file is touched, so a doomed call
// leaves nothing on disk.
func (s *Store) checkAdd(id uint32, mode addMode, cur *segment) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.checkAddLocked(id, mode, cur)
}

// install re-checks ordering under the write lock (the set may have changed
// during I/O since checkAdd) and adds seg.
func (s *Store) install(seg *segment, mode addMode, cur *segment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkAddLocked(seg.name.ID, mode, cur); err != nil {
		return err
	}
	s.segs[seg.name.ID] = seg
	// cur (addRoll) and seg (addSealed) were already sealed by seal.
	switch mode {
	case addActive, addRoll:
		s.active = seg
	case addSealed, addOutput:
	}
	return nil
}

// checkAddLocked enforces the file-ID order of ARCHITECTURE §6: unique IDs,
// a new active segment above every file, a sealed segment below the active
// one (IDs only grow: DD 2.1, Storage item 4). A compaction output may take
// any free ID, also one above the active segment's: the engine reserves it
// from the counter rolls use, and its place in replay order is its interval
// (DD 2.1, Storage item 8). s.mu must be held.
func (s *Store) checkAddLocked(id uint32, mode addMode, cur *segment) error {
	if s.closed {
		return ErrStoreClosed
	}
	if _, dup := s.segs[id]; dup {
		return fmt.Errorf("%w: file %d is already open", ErrSegmentOrder, id)
	}
	switch mode {
	case addActive, addRoll:
		if mode == addActive && s.active != nil {
			return fmt.Errorf("%w: active segment %d already exists", ErrSegmentOrder, s.active.name.ID)
		}
		// Internal assertion: only overlapping Roll calls could change the
		// active segment here, and writeMu refuses those (ARCHITECTURE §6).
		if mode == addRoll && s.active != cur {
			return fmt.Errorf("%w: active segment changed during roll", ErrSegmentOrder)
		}
		for other := range s.segs {
			if other > id {
				return fmt.Errorf("%w: new active segment %d is not above file %d", ErrSegmentOrder, id, other)
			}
		}
	case addSealed:
		if s.active != nil && id > s.active.name.ID {
			return fmt.Errorf("%w: sealed segment %d is above active segment %d", ErrSegmentOrder, id, s.active.name.ID)
		}
	case addOutput:
	}
	return nil
}

// discard closes and deletes a created-but-never-installed file. No dir sync:
// if the delete is lost in a crash, recovery just finds an empty segment.
func (s *Store) discard(seg *segment) error {
	errs := []error{seg.close()}
	if err := s.fsys.Remove(seg.path); err != nil {
		errs = append(errs, fmt.Errorf("storage: remove %s: %w", seg.path, err))
	}
	return errors.Join(errs...)
}

// syncDir makes dir changes durable; failure damages the Store.
func (s *Store) syncDir() error {
	if err := s.fsys.SyncDir(s.dir); err != nil {
		s.damaged.Store(true)
		return fmt.Errorf("%w: sync directory %s: %w", ErrStoreDamaged, s.dir, err)
	}
	return nil
}

// detach validates all IDs and removes them from the set under one lock,
// returning the segments to close outside it.
func (s *Store) detach(ids []uint32) ([]*segment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrStoreClosed
	}
	for _, id := range ids {
		seg, ok := s.segs[id]
		if !ok {
			return nil, fmt.Errorf("%w: drop file %d", ErrFileNotFound, id)
		}
		if seg == s.active {
			return nil, fmt.Errorf("%w: cannot drop active segment %d", ErrSegmentOrder, id)
		}
	}
	dropped := make([]*segment, 0, len(ids))
	for _, id := range ids {
		if seg, ok := s.segs[id]; ok {
			delete(s.segs, id)
			dropped = append(dropped, seg)
		}
	}
	return dropped, nil
}
