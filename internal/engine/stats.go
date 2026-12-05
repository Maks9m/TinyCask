package engine

// Stats is a point-in-time snapshot of the engine's counters (DD 2.8.4).
type Stats struct {
	// Keys is the number of live keys in KeyDir.
	Keys int
	// Segments is the number of seg_ files, the active segment included.
	Segments int
	// DataFiles is the number of data files: segments plus compaction outputs.
	DataFiles int
	// LiveBytes is the total size of the records KeyDir points at.
	LiveBytes int64
	// DiskBytes is the total size of all data files.
	DiskBytes int64
	// GarbageRatio is 1 - LiveBytes/DiskBytes, in [0, 1]; 0 when DiskBytes is 0.
	GarbageRatio float64
	// ReadOnly is true once the store refuses writes (DD 2.3.1.7). It reads
	// the store's own state, so it can never disagree with what a write
	// would get (ARCHITECTURE §6).
	ReadOnly bool
	// Compactions is the number of merges that completed in this run,
	// started by Compact or by the automatic trigger (DD 2.5).
	Compactions uint64
}

// Stats returns the current counters (final values after Close). Read without
// the writer lock, so under load fields may be a few records apart.
func (e *Engine) Stats() Stats {
	live := e.liveBytes.Load()
	disk := e.diskBytes.Load()
	segments, files := e.store.FileCounts()
	return Stats{
		Keys:         e.keydir.Len(),
		Segments:     segments,
		DataFiles:    files,
		LiveBytes:    live,
		DiskBytes:    disk,
		GarbageRatio: garbageRatio(live, disk),
		ReadOnly:     !e.store.Writable(),
		Compactions:  e.completedCompactions.Load(),
	}
}

// garbageRatio is clamped because live and disk are loaded separately.
func garbageRatio(live, disk int64) float64 {
	if disk <= 0 {
		return 0
	}
	return min(max(1-float64(live)/float64(disk), 0), 1)
}
