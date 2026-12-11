package engine

import (
	"fmt"

	"github.com/Maks9m/TinyCask/internal/compactor"
	"github.com/Maks9m/TinyCask/internal/storage"
)

// windowChoice is the window selectWindow picked: sealed files
// [Start, End) in replay order.
type windowChoice struct {
	Start, End int
	// Clean is true if the window has clean predecessors (DD 2.5).
	Clean bool
	// Reclaim is R(W), Size the window's total size.
	Reclaim, Size int64
}

// selectWindow is the step's window policy (DD 2.5.8), a pure function over
// the sealed files' counters in replay order. For a window W,
//
//	R(W) = Σ (Size − Live)          if W has clean predecessors,
//	R(W) = Σ (Size − Live − Tomb)   otherwise (its tombstones are kept);
//
// W is admissible if ΣSize ≤ maxBytes or W is a single file, and R(W) > 0
// and R(W) ≥ ratio·ΣSize. It returns the admissible window with the largest
// R(W), then the smallest ΣSize, then the oldest (lowest start, then the
// shortest); ok is false if none is admissible. Every contiguous window is
// tried: quadratic in the number of sealed files, which is small.
func selectWindow(files []fileCounters, maxBytes int64, ratio float64) (best windowChoice, ok bool) {
	clean := true // no file before start holds a stale PUT
	for start := range files {
		var reclaim, size int64
		for end := start + 1; end <= len(files); end++ {
			f := files[end-1]
			size += f.Size
			if end-start > 1 && size > maxBytes {
				break // sizes are non-negative: longer windows are bigger still
			}
			reclaim += f.Size - f.Live
			if !clean {
				reclaim -= f.Tomb
			}
			if reclaim <= 0 || float64(reclaim) < ratio*float64(size) {
				continue
			}
			c := windowChoice{Start: start, End: end, Clean: clean, Reclaim: reclaim, Size: size}
			if !ok || c.Reclaim > best.Reclaim || (c.Reclaim == best.Reclaim && c.Size < best.Size) {
				best, ok = c, true
			}
		}
		if f := files[start]; f.Size-f.Live-f.Tomb != 0 {
			clean = false
		}
	}
	return best, ok
}

// planStepLocked is step 1 of a step (ARCHITECTURE §5.5): no roll; the
// window is selectWindow's over the sealed files, and only then is M
// reserved, so a step with nothing to do uses no ID. No merge is pending
// (single-flight), so the counters are exact. e.mu must be held.
func (e *Engine) planStepLocked() (compactor.Job, bool, error) {
	sealed := e.store.SealedFiles()
	counters := make([]fileCounters, len(sealed))
	for i, f := range sealed {
		if c, ok := e.files[f.ID]; ok {
			counters[i] = *c
		}
	}
	w, ok := selectWindow(counters, e.opts.CompactMaxBytes, e.opts.CompactRatio)
	if !ok {
		return compactor.Job{}, false, nil
	}
	output, err := e.reserveIDLocked()
	if err != nil {
		return compactor.Job{}, false, e.translateWrite(fmt.Errorf("engine: compact step: %w", err))
	}
	return e.windowJobLocked(sealed[w.Start:w.End], w.Clean, output), true, nil
}

// windowJobLocked builds the merge of window, a run of sealed files
// adjacent in replay order and listed in that order, into output M
// (ARCHITECTURE §5.5 step 1). The output's interval is the union of the
// window's, which for adjacent files is the first's Lo to the last's Hi
// (DD 2.5.2). e.mu must be held.
func (e *Engine) windowJobLocked(window []storage.FileName, clean bool, output uint32) compactor.Job {
	ids := make([]uint32, len(window))
	for i, f := range window {
		ids[i] = f.ID
	}
	return compactor.Job{
		Store:             e.store,
		Index:             e.keydir,
		Output:            output,
		Interval:          window[0].Interval().Union(window[len(window)-1].Interval()),
		Inputs:            ids,
		CleanPredecessors: clean,
		SyncActive:        e.opts.Sync != SyncAlways,
		Hooks:             compactor.Hooks{AfterCopy: e.opts.hooks.afterCopy, AfterSwap: e.opts.hooks.afterSwap},
	}
}
