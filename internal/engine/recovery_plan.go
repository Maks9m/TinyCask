package engine

import (
	"cmp"
	"fmt"
	"math"
	"slices"

	"github.com/Maks9m/TinyCask/internal/storage"
)

// recoveryPlan is decided from the directory listing alone, before any file
// is opened or changed (ARCHITECTURE §5.4 step 2).
type recoveryPlan struct {
	// remove: every *.tmp, every superseded data file, and every hint whose
	// data file does not survive planning (DD 2.4.2). Hints rejected while
	// replaying are removed with them (replayResult.rejected).
	remove []storage.FileName
	// replay: the surviving data files in replay order, by ascending
	// interval (DD 2.1, Storage item 8; DD 2.4.3).
	replay []replayItem
	nextID uint32 // new active segment: one above every number in a name
}

// replayItem is one surviving data file and its hint: an output's
// (DD 2.2.2) or a sealed segment's (DD 2.2.3).
type replayItem struct {
	name storage.FileName
	hint *storage.FileName // nil: no hint file
}

// planRecovery applies the naming and supersession rules (DD 2.4.2). Non-data
// names like LOCK are ignored; a malformed data name, two surviving data
// files whose intervals overlap, or two that share an ID fail. It changes
// nothing on disk.
func planRecovery(names []string) (recoveryPlan, error) {
	var (
		data, hints, outputs []storage.FileName
		maxNum               uint32
		seen                 bool
		plan                 = recoveryPlan{nextID: firstSegmentID}
	)
	for _, base := range names {
		name, ok, err := storage.ParseFileName(base)
		if err != nil {
			return recoveryPlan{}, err
		}
		if !ok {
			continue
		}
		// Every number counts, *.tmp included, so a reserved ID is never
		// reused (DD 2.4.7).
		iv := name.Interval()
		maxNum, seen = max(maxNum, name.ID, iv.Lo, iv.Hi), true
		switch name.Kind {
		case storage.KindSegment:
			data = append(data, name)
		case storage.KindCompact:
			data = append(data, name)
			outputs = append(outputs, name)
		case storage.KindHint, storage.KindSegmentHint:
			hints = append(hints, name)
		case storage.KindCompactTmp, storage.KindHintTmp, storage.KindSegmentHintTmp:
			plan.remove = append(plan.remove, name)
		}
	}
	if seen {
		if maxNum == math.MaxUint32 {
			// No ID is left for the new active segment; only a damaged or
			// hand-made name gets here (DD 2.1, Storage item 7).
			return recoveryPlan{}, fmt.Errorf("%w: file IDs exhausted at %d", ErrCorrupt, maxNum)
		}
		plan.nextID = maxNum + 1
	}

	var survivors []storage.FileName
	for _, f := range data {
		if supersededBy(f, outputs) {
			plan.remove = append(plan.remove, f)
		} else {
			survivors = append(survivors, f)
		}
	}
	if err := sortDisjoint(survivors); err != nil {
		return recoveryPlan{}, err
	}

	pos := make(map[storage.FileName]int, len(survivors))
	plan.replay = make([]replayItem, len(survivors))
	for i, f := range survivors {
		pos[f] = i
		plan.replay[i] = replayItem{name: f}
	}
	for _, h := range hints {
		data, _ := h.DataFile()
		if i, ok := pos[data]; ok {
			// Each surviving data file uses its own hint (DD 2.4.6).
			plan.replay[i].hint = &h
		} else {
			// Its data file is superseded or missing (DD 2.4.2).
			plan.remove = append(plan.remove, h)
		}
	}
	return plan, nil
}

// supersededBy reports whether a compaction output with a higher ID holds
// f's interval (DD 2.4.2): f's current records are in that output. For
// equal intervals the higher ID wins. Containment is transitive, so whether
// the containing output survives does not matter.
func supersededBy(f storage.FileName, outputs []storage.FileName) bool {
	for _, c := range outputs {
		if c.ID > f.ID && c.Interval().Contains(f.Interval()) {
			return true
		}
	}
	return false
}

// sortDisjoint sorts the surviving data files into replay order and fails
// if two intervals overlap, which merges never produce (DD 2.4.2), or two
// files share an ID, which KeyDir could not tell apart. Sorted by Lo, any
// overlap shows up between adjacent files.
func sortDisjoint(files []storage.FileName) error {
	slices.SortFunc(files, func(a, b storage.FileName) int {
		return cmp.Compare(a.Interval().Lo, b.Interval().Lo)
	})
	ids := make(map[uint32]storage.FileName, len(files))
	for i, f := range files {
		if other, dup := ids[f.ID]; dup {
			return fmt.Errorf("%w: %s and %s share file ID %d", ErrCorrupt, other, f, f.ID)
		}
		ids[f.ID] = f
		if i > 0 && files[i-1].Interval().Overlaps(f.Interval()) {
			return fmt.Errorf("%w: intervals of %s %v and %s %v partly overlap", ErrCorrupt,
				files[i-1], files[i-1].Interval(), f, f.Interval())
		}
	}
	return nil
}
