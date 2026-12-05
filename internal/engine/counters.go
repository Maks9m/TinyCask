package engine

// fileCounters are one data file's counters (DD 2.5, ARCHITECTURE §4):
// Size is the file's size, Live the size of the PUT records KeyDir points
// at in it, Tomb the size of its tombstone records. Size − Live − Tomb is
// the size of its stale PUT records.
type fileCounters struct {
	Size, Live, Tomb int64
}

// counterSet holds the counters of every data file by file ID. It is
// guarded by the engine's writer lock, or used before the engine is shared
// (ARCHITECTURE §6).
type counterSet map[uint32]*fileCounters

// of returns id's counters, creating zero ones on first use.
func (s counterSet) of(id uint32) *fileCounters {
	c, ok := s[id]
	if !ok {
		c = &fileCounters{}
		s[id] = c
	}
	return c
}

// snapshot copies the counters, for callers that read them outside the
// writer lock.
func (s counterSet) snapshot() map[uint32]fileCounters {
	out := make(map[uint32]fileCounters, len(s))
	for id, c := range s {
		out[id] = *c
	}
	return out
}
