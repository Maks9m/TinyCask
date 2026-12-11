package engine

import (
	"fmt"
	"math"
)

// peekIDLocked returns the next free file ID without taking it. Rolls and
// compaction outputs take IDs from this one counter, so no ID is handed out
// twice and IDs only grow (DD 2.1, Storage item 4; ARCHITECTURE §6).
// Recovery starts it one above the new active segment.
//
// With no uint32 left it makes the store refuse writes and returns an error
// wrapping storage.ErrIDsExhausted (DD 2.1, Storage item 7). e.mu must be
// held.
func (e *Engine) peekIDLocked() (uint32, error) {
	if e.nextID > math.MaxUint32 {
		return 0, fmt.Errorf("engine: reserve file ID: %w", e.store.ExhaustIDs())
	}
	return uint32(e.nextID), nil // safe: checked against MaxUint32 above
}

// reserveIDLocked takes the next free file ID for a compaction output. It
// is used up even if the merge fails, since a .tmp of that name may be
// left behind (ARCHITECTURE §5.4 step 6). e.mu must be held.
func (e *Engine) reserveIDLocked() (uint32, error) {
	id, err := e.peekIDLocked()
	if err != nil {
		return 0, err
	}
	e.nextID++
	return id, nil
}

// rollLocked seals the active segment and makes the next free ID the active
// segment (ARCHITECTURE §5.6). The ID is taken only if the roll succeeds: a
// roll that failed while the store stays writable created no file, so the
// next roll may use the same ID. The segment the roll sealed is queued for
// the hint writer (DD 2.2.3.1); queueing never blocks. e.mu must be held.
func (e *Engine) rollLocked() error {
	id, err := e.peekIDLocked()
	if err != nil {
		return err
	}
	sealed, _, hadActive := e.store.Active()
	if err = e.store.Roll(id); err != nil {
		return err
	}
	e.nextID++
	if hadActive {
		e.segmentHints.push(sealed)
	}
	return nil
}
