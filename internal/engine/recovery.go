package engine

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"

	"github.com/Maks9m/TinyCask/internal/index"
	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs"
)

// recoveryPlan is decided from the directory listing alone, before any file
// is opened or changed.
type recoveryPlan struct {
	// remove: every *.tmp, every file superseded by the highest
	// compact_<M>.data, and every hint whose data file does not survive
	// planning (DD 2.4.2). A hint rejected while replaying joins it.
	remove []storage.FileName
	// replay: the remaining data files, by ascending ID = write order
	// (DD 2.4.3).
	replay []storage.FileName
	// hint is compact_<M>.hint of the surviving compact_<M>.data, or nil.
	// Only the highest compaction output survives, so there is at most one.
	hint   *storage.FileName
	nextID uint32 // new active segment: one above every file seen
}

// tailCut is a torn or corrupt tail in the highest-ID file.
type tailCut struct {
	name   storage.FileName
	offset int64 // end of the last valid record; cut back to here
	size   int64 // size before the cut
}

// recover rebuilds KeyDir and counters and creates the active segment
// (ARCHITECTURE §5.4). Runs inside Open before sharing, so no writer lock.
//
// All files are scanned before anything on disk changes, so corruption in a
// sealed file leaves the directory untouched. Then: remove stale files,
// repair the tail, register files, create the active segment. Each step is
// idempotent, so after an I/O error the next Open finishes the job.
func (e *Engine) recover(fsys vfs.FS) error {
	names, err := fsys.List(e.dir)
	if err != nil {
		return fmt.Errorf("engine: list %s: %w", e.dir, err)
	}
	plan, err := planRecovery(names)
	if err != nil {
		// A malformed data-file name means the directory can't be trusted:
		// translate makes it ErrCorrupt (DD 2.1).
		return translate(fmt.Errorf("engine: recover %s: %w", e.dir, err))
	}

	var cut *tailCut
	for i, name := range plan.replay {
		// ignoreHints scans instead and leaves the hint on disk.
		if plan.hint != nil && plan.hint.ID == name.ID && !e.opts.ignoreHints {
			var used bool
			if used, err = e.replayHint(fsys, name, *plan.hint); err != nil {
				return err
			}
			if used {
				continue // the data file is not read (DD 2.4.3)
			}
			plan.remove = append(plan.remove, *plan.hint)
		}
		last := i == len(plan.replay)-1
		if cut, err = e.replayFile(fsys, name, last); err != nil {
			return err
		}
	}

	if err = e.removeStale(fsys, plan.remove); err != nil {
		return err
	}
	if cut != nil {
		if err = e.repairTail(fsys, *cut); err != nil {
			return err
		}
	}
	for _, name := range plan.replay {
		if err = e.store.Register(name); err != nil {
			return e.translateWrite(fmt.Errorf("engine: recover: register %s: %w", name, err))
		}
	}
	if err = e.store.CreateActive(plan.nextID); err != nil {
		return e.translateWrite(fmt.Errorf("engine: create active segment %d: %w", plan.nextID, err))
	}
	// Registered sizes already reflect the tail cut.
	e.diskBytes.Store(e.store.DiskBytes())
	return nil
}

// planRecovery applies the naming rules (ARCHITECTURE §5.4 step 2). Non-data
// names like LOCK are ignored; a malformed data name fails.
func planRecovery(names []string) (recoveryPlan, error) {
	var (
		files      []storage.FileName
		maxID      uint32
		compactID  uint32
		hasCompact bool
	)
	for _, base := range names {
		name, ok, err := storage.ParseFileName(base)
		if err != nil {
			return recoveryPlan{}, err
		}
		if !ok {
			continue
		}
		files = append(files, name)
		maxID = max(maxID, name.ID)
		if name.Kind == storage.KindCompact && (!hasCompact || name.ID > compactID) {
			compactID, hasCompact = name.ID, true
		}
	}

	plan := recoveryPlan{nextID: firstSegmentID}
	if len(files) > 0 {
		// *.tmp counts too, so a reserved ID is never reused.
		if maxID == math.MaxUint32 {
			return recoveryPlan{}, fmt.Errorf("file IDs exhausted at %d", maxID)
		}
		plan.nextID = maxID + 1
	}
	for _, f := range files {
		switch {
		case f.Kind == storage.KindHint && hasCompact && f.ID == compactID:
			// The one hint whose data file survives (DD 2.4.6).
			plan.hint = &f
		case f.Readable() && (!hasCompact || f.ID >= compactID):
			plan.replay = append(plan.replay, f)
		default:
			// *.tmp, a superseded data file, or a hint that is superseded
			// or has no data file (DD 2.4.2).
			plan.remove = append(plan.remove, f)
		}
	}
	// The listing is sorted by name (compact_* before seg_*), so re-sort by ID.
	slices.SortFunc(plan.replay, func(a, b storage.FileName) int { return cmp.Compare(a.ID, b.ID) })
	for i := 1; i < len(plan.replay); i++ {
		if a, b := plan.replay[i-1], plan.replay[i]; a.ID == b.ID {
			// KeyDir entries name files by ID only, so IDs must be unique.
			return recoveryPlan{}, fmt.Errorf("%w: %s and %s share file ID %d", ErrCorrupt, a, b, a.ID)
		}
	}
	return plan, nil
}

// replayFile scans one file into KeyDir and liveBytes. It changes nothing on
// disk: a cut is only planned.
//
// An early stop is classified by the bytes (DD 2.4.4): a torn tail in the
// last file, if that file is a seg_, becomes a planned tailCut; any other
// stop is ErrCorrupt naming the file and offset. An I/O error says nothing
// about the bytes, so it fails Open without a verdict: nothing on disk
// changes and the next Open classifies again. (Open still reports it as
// ErrCorrupt, the catch-all of DD 2.3.3.4.)
func (e *Engine) replayFile(fsys vfs.FS, name storage.FileName, last bool) (*tailCut, error) {
	path := filepath.Join(e.dir, name.String())
	f, err := fsys.Open(path)
	if err != nil {
		return nil, fmt.Errorf("engine: recover: open %s: %w", path, err)
	}
	cut, err := e.scanAndClassify(f, path, name, last)
	// Handle opened only for reading: a failed Close loses nothing, but
	// still report it.
	if cerr := f.Close(); cerr != nil {
		return nil, errors.Join(err, fmt.Errorf("engine: recover: close %s: %w", path, cerr))
	}
	return cut, err
}

// scanAndClassify replays f and, on an early stop, decides whether it is a
// cuttable torn tail. f stays open for ClassifyStop.
func (e *Engine) scanAndClassify(f vfs.File, path string, name storage.FileName, last bool) (*tailCut, error) {
	size, err := f.Size()
	if err != nil {
		return nil, fmt.Errorf("engine: recover: size of %s: %w", path, err)
	}
	sc := storage.NewScanner(f, size, storage.ScanOptions{})
	scanErr := e.replayRecords(sc, name.ID)
	if scanErr == nil {
		return nil, nil
	}
	if !errors.Is(scanErr, storage.ErrCorrupt) {
		return nil, fmt.Errorf("engine: recover: scan %s: %w", path, scanErr)
	}
	stop := sc.Offset()
	class, err := storage.ClassifyStop(f, stop, size)
	if err != nil {
		return nil, fmt.Errorf("engine: recover: classify stop in %s at offset %d: %w", path, stop, err)
	}
	if class == storage.TornTail && last && name.Kind == storage.KindSegment {
		return &tailCut{name: name, offset: stop, size: size}, nil
	}
	return nil, translate(fmt.Errorf("engine: recover: file %s is corrupt at offset %d (%s): %w",
		path, stop, corruptReason(class, last, name), scanErr))
}

// corruptReason says why an early stop cannot be cut (DD 2.4.4).
func corruptReason(class storage.StopClass, last bool, name storage.FileName) string {
	switch {
	case class == storage.Damaged:
		return "a valid record follows the bad bytes"
	case !last:
		return "torn tail in a file that is not the newest"
	default:
		return "torn tail in a " + name.Kind.String() + " file, which is synced before use"
	}
}

// replayRecords applies records in order through applyLocked, the same
// helper the commit leader uses (ARCHITECTURE §4): PUT points the key here,
// DELETE removes it. Returns sc.Err().
func (e *Engine) replayRecords(sc *storage.Scanner, fileID uint32) error {
	for sc.Next() {
		rec := sc.Record()
		if !rec.Type.Valid() {
			// Decode rejects unknown types; reaching here is a codec bug.
			return fmt.Errorf("%w: file %d offset %d: record type %d", ErrCorrupt, fileID, sc.RecordOffset(), rec.Type)
		}
		e.applyLocked(rec.Key, rec.Type, index.Entry{
			FileID: fileID,
			// safe: the scanner checked the value against the file size,
			// and a ValSize field is a uint32
			ValueSize:   uint32(len(rec.Value)),
			ValueOffset: sc.ValueOffset(),
			Timestamp:   rec.Timestamp,
		})
	}
	return sc.Err()
}

// removeStale deletes *.tmp and superseded files, then syncs the dir so the
// deletes are durable (DD 2.4.5, DD 2.7.2).
func (e *Engine) removeStale(fsys vfs.FS, stale []storage.FileName) error {
	if len(stale) == 0 {
		return nil
	}
	for _, name := range stale {
		path := filepath.Join(e.dir, name.String())
		if err := fsys.Remove(path); err != nil {
			return fmt.Errorf("engine: recover: remove %s: %w", path, err)
		}
	}
	if err := fsys.SyncDir(e.dir); err != nil {
		return fmt.Errorf("engine: recover: sync directory %s: %w", e.dir, err)
	}
	return nil
}

// repairTail truncates the highest-ID file to its last valid record and fsyncs
// it (DD 2.4.4, DD 2.4.5, DD 2.7.2). Failure fails Open: the file's state is unknown.
func (e *Engine) repairTail(fsys vfs.FS, cut tailCut) error {
	path := filepath.Join(e.dir, cut.name.String())
	f, err := fsys.Open(path)
	if err != nil {
		return fmt.Errorf("engine: recover: open %s for repair: %w", path, err)
	}
	var werr error
	if err = f.Truncate(cut.offset); err != nil {
		werr = fmt.Errorf("engine: recover: truncate %s to %d: %w", path, cut.offset, err)
	} else if err = f.Sync(); err != nil {
		werr = fmt.Errorf("engine: recover: sync %s: %w", path, err)
	}
	if err = f.Close(); err != nil {
		werr = errors.Join(werr, fmt.Errorf("engine: recover: close %s: %w", path, err))
	}
	if werr != nil {
		return werr
	}
	e.opts.Logger.Warn("engine: truncated torn tail",
		"file", path, "offset", cut.offset, "dropped_bytes", cut.size-cut.offset)
	return nil
}
