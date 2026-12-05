package simfs

import (
	"maps"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
)

// The crash model of DD 3.3 items 4–5 and ARCHITECTURE §11: a process crash
// keeps everything the OS has, a power loss keeps only what was synced.

// RestartMode chooses what Restart keeps: KeepAll, LoseUnsynced or
// KeepUnsyncedPrefix(rng).
type RestartMode interface {
	// keep returns how many of a file's unsynced bytes survive.
	keep(unsynced int64) int64
	// powerLoss reports whether pending directory operations are undone.
	powerLoss() bool
}

// FixedMode is a RestartMode with no randomness.
type FixedMode int

const (
	// KeepAll is a process crash: every byte and every pending directory
	// operation survives (still pending, so a later power loss can undo it).
	KeepAll FixedMode = iota
	// LoseUnsynced is a power loss: every file is cut to its synced length and
	// directory operations not followed by SyncDir are undone.
	LoseUnsynced
)

func (m FixedMode) keep(unsynced int64) int64 {
	if m == KeepAll {
		return unsynced
	}
	return 0
}

func (m FixedMode) powerLoss() bool { return m != KeepAll }

// prefixMode keeps a random prefix of each file's unsynced bytes.
type prefixMode struct{ rng *rand.Rand }

// KeepUnsyncedPrefix is a power loss that keeps, per file, a prefix of the
// unsynced bytes of random length (0 to all), drawn from rng in path order so
// a seed replays exactly. Pending directory operations are undone.
func KeepUnsyncedPrefix(rng *rand.Rand) RestartMode { return prefixMode{rng: rng} }

// keep draws only for files with unsynced bytes, so files that are fully
// synced do not shift the draws of the others.
func (m prefixMode) keep(unsynced int64) int64 {
	if unsynced == 0 {
		return 0
	}
	return m.rng.Int64N(unsynced + 1)
}

func (prefixMode) powerLoss() bool { return true }

// Restart simulates a reboot after a crash (or none): clears the crash, kills
// all existing handles (calls return ErrCrashed), releases all locks (like
// process death with flock) and disarms FailNth, OnNext and TearAt. Quota,
// BytesWritten and the log persist. A nil mode means KeepAll.
//
// On a power loss the namespace returns to its durable state (the last
// SyncDir of each directory); entries whose parent directory did not survive
// are gone too. Then each surviving file keeps its synced bytes plus what
// mode allows of the rest.
func (s *SimFS) Restart(mode RestartMode) {
	if mode == nil {
		mode = KeepAll
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flt.gen++
	s.flt.crashed = false
	s.flt.tearArmed = false
	clear(s.flt.nth)
	clear(s.flt.hooks)
	if mode.powerLoss() {
		s.restoreDurable()
	}
	seen := make(map[*inode]bool)
	for _, p := range slices.Sorted(maps.Keys(s.files)) {
		ino := s.files[p]
		ino.locked = false
		if seen[ino] {
			continue
		}
		seen[ino] = true
		unsynced := int64(len(ino.data)) - ino.synced
		ino.data = ino.data[:ino.synced+mode.keep(unsynced)]
		if mode.powerLoss() {
			// What survived a power loss was on disk. After a process crash
			// the unsynced bytes are still only in the page cache.
			ino.synced = int64(len(ino.data))
		}
	}
}

// syncDir makes the current entries of dir durable: creates, renames and
// removes of files and subdirectories directly inside it. Caller holds s.mu.
func (s *SimFS) syncDir(dir string) {
	inDir := func(p string) bool { return p != dir && filepath.Dir(p) == dir }
	maps.DeleteFunc(s.durable.files, func(p string, _ *inode) bool { return inDir(p) })
	maps.DeleteFunc(s.durable.dirs, func(p string, _ struct{}) bool { return inDir(p) })
	for p, ino := range s.files {
		if inDir(p) {
			s.durable.files[p] = ino
		}
	}
	for p := range s.dirs {
		if inDir(p) {
			s.durable.dirs[p] = struct{}{}
		}
	}
}

// restoreDurable replaces the namespace with its durable copy, dropping
// entries whose parent chain is not durable. Caller holds s.mu.
func (s *SimFS) restoreDurable() {
	s.dirs = make(map[string]struct{})
	// Shallow paths first, so each parent is decided before its children.
	dirs := slices.SortedFunc(maps.Keys(s.durable.dirs), byDepth)
	for _, d := range dirs {
		if s.isDir(filepath.Dir(d)) {
			s.dirs[d] = struct{}{}
		}
	}
	s.files = make(map[string]*inode)
	for p, ino := range s.durable.files {
		if s.isDir(filepath.Dir(p)) {
			s.files[p] = ino
		}
	}
	s.durable.files = maps.Clone(s.files)
	s.durable.dirs = maps.Clone(s.dirs)
}

// byDepth orders paths by separator count, then lexically.
func byDepth(a, b string) int {
	da, db := strings.Count(a, string(filepath.Separator)), strings.Count(b, string(filepath.Separator))
	if da != db {
		return da - db
	}
	return strings.Compare(a, b)
}
