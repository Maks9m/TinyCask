package engine

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/Maks9m/TinyCask/internal/index"
	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs"
)

// tailCut is a torn tail in the last file in replay order.
type tailCut struct {
	name   storage.FileName
	offset int64 // end of the last valid record; cut back to here
	size   int64 // size before the cut
}

// replayResult is what replaying the plan decided, before anything on disk
// changes.
type replayResult struct {
	cut *tailCut // torn tail of the last file, or nil
	// rejected: hints that failed a trust rule (DD 2.4.6), and the hint of
	// a last segment whose tail is cut. All are removed with the plan's.
	rejected []storage.FileName
	// needHint: sealed segments that end recovery without a hint file;
	// the hint writer gets them once the engine runs (DD 2.2.3.1).
	needHint []uint32
}

// recover rebuilds KeyDir and counters and creates the active segment
// (ARCHITECTURE §5.4). Runs inside Open before sharing, so no writer lock.
//
// All files are scanned before anything on disk changes, so corruption in a
// sealed file leaves the directory untouched. Then: remove stale files,
// repair the tail, register files, create the active segment. Each step is
// idempotent, so after an I/O error the next Open finishes the job.
func (e *Engine) recover(fsys vfs.FS) error {
	plan, err := e.planDir(fsys)
	if err != nil {
		return err
	}
	res, err := e.replay(fsys, plan)
	if err != nil {
		return err
	}

	if err = e.removeStale(fsys, append(plan.remove, res.rejected...)); err != nil {
		return err
	}
	if res.cut != nil {
		if err = e.repairTail(fsys, *res.cut); err != nil {
			return err
		}
	}
	for _, rf := range plan.replay {
		if err = e.store.Register(rf.name); err != nil {
			return e.translateWrite(fmt.Errorf("engine: recover: register %s: %w", rf.name, err))
		}
	}
	if err = e.store.CreateActive(plan.nextID); err != nil {
		return e.translateWrite(fmt.Errorf("engine: create active segment %d: %w", plan.nextID, err))
	}
	// The ID counter continues above the active segment (ARCHITECTURE §5.4).
	e.nextID = uint64(plan.nextID) + 1
	// Registered sizes already reflect the tail cut.
	e.diskBytes.Store(e.store.DiskBytes())
	// Written once the background tasks start (DD 2.4.7).
	e.segmentHints.push(res.needHint...)
	return nil
}

// planDir lists the directory and plans recovery (DD 2.4.2).
func (e *Engine) planDir(fsys vfs.FS) (recoveryPlan, error) {
	names, err := fsys.List(e.dir)
	if err != nil {
		return recoveryPlan{}, fmt.Errorf("engine: list %s: %w", e.dir, err)
	}
	plan, err := planRecovery(names)
	if err != nil {
		// A malformed data-file name means the directory can't be trusted:
		// translate makes it ErrCorrupt (DD 2.1).
		return recoveryPlan{}, translate(fmt.Errorf("engine: recover %s: %w", e.dir, err))
	}
	return plan, nil
}

// replay loads every file of the plan into KeyDir and the counters, in
// replay order (DD 2.4.3): from its hint if the hint is trusted, by a
// full scan otherwise. It only reads: the result says what to change.
//
// The segment last in replay order is always scanned, its hint unused,
// because the torn-tail rule needs its bytes (DD 2.2.3.6, DD 2.4.6). Its
// hint stays on disk for the next Open, when the segment is no longer
// last, unless its tail is cut: then the hint no longer tiles it and is
// removed.
func (e *Engine) replay(fsys vfs.FS, plan recoveryPlan) (replayResult, error) {
	var res replayResult
	for i, rf := range plan.replay {
		last := i == len(plan.replay)-1
		lastSegment := last && rf.name.Kind == storage.KindSegment
		hasHint := rf.hint != nil
		// ignoreHints scans instead and leaves the hint on disk.
		if hasHint && !e.opts.ignoreHints && !lastSegment {
			used, err := e.replayHint(fsys, rf.name, *rf.hint)
			if err != nil {
				return replayResult{}, err
			}
			if used {
				continue // the data file is not read (DD 2.4.3)
			}
			res.rejected = append(res.rejected, *rf.hint)
			hasHint = false
		}
		cut, err := e.replayFile(fsys, rf.name, last)
		if err != nil {
			return replayResult{}, err
		}
		if cut != nil {
			res.cut = cut
			if hasHint {
				res.rejected = append(res.rejected, *rf.hint)
				hasHint = false
			}
		}
		if rf.name.Kind == storage.KindSegment && !hasHint {
			res.needHint = append(res.needHint, rf.name.ID)
		}
	}
	return res, nil
}

// replayFile scans one file into KeyDir, liveBytes and the file's counters
// (DD 2.4.3). It changes nothing on disk: a cut is only planned.
//
// An early stop is classified by the bytes (DD 2.4.4): a torn tail in the
// last file, if that file is a seg_, becomes a planned tailCut; any other
// stop is ErrCorrupt naming the file and offset. An I/O error says nothing
// about the bytes, so it fails Open without a verdict: nothing on disk
// changes and the next Open classifies again. (Open reports it as ErrIO,
// the catch-all of DD 2.3.3.4.)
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
	// The file's Size counter (DD 2.5): its size after a planned cut, which
	// is where the scan stopped. If Open fails instead, nothing is kept.
	e.files.of(name.ID).Size = sc.Offset()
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

// repairTail truncates the last file in replay order to its last valid
// record and fsyncs it (DD 2.4.4, DD 2.4.5, DD 2.7.2). Failure fails Open:
// the file's state is unknown.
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
