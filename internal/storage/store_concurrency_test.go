package storage

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/vfs"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// TestStore_ConcurrentWriteGuardRefusesOverlap (ARCHITECTURE §6): while an
// Append is inside its Write, a second Append, CreateActive or Roll returns
// ErrConcurrentWrite and touches nothing. Register, Drop and ReadAt are not
// writes to the active segment, so they still run.
func TestStore_ConcurrentWriteGuardRefusesOverlap(t *testing.T) {
	t.Parallel()
	s, ffs, dir, _ := buildSealed(t, 2) // seg 1, 2 sealed; 3 active
	f, err := ffs.Create(segPath(dir, 0))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	frame := testFrame(t, "outer", 8)
	var inner []string
	ffs.OnNext(simfs.OpWrite, func(string) {
		mark := len(ffs.Log())
		_, _, appendErr := s.Append(testFrame(t, "inner", 1))
		assert.ErrorIs(t, appendErr, ErrConcurrentWrite, "Append")
		assert.ErrorIs(t, s.Roll(9), ErrConcurrentWrite, "Roll")
		assert.ErrorIs(t, s.CreateActive(9), ErrConcurrentWrite, "CreateActive")
		inner = opsSince(ffs, mark)

		assert.NoError(t, s.Register(FileName{Kind: KindSegment, ID: 0}), "Register is not guarded")
		assert.NoError(t, s.Drop([]uint32{1}), "Drop is not guarded")
	})
	off := appendFrame(t, s, frame, 3)
	assert.Empty(t, inner, "refused calls touch no file")
	assert.True(t, s.Writable(), "an overlap is a caller bug, not damage")
	requireReadable(t, s, 3, off, frame)
	assert.Equal(t, off+int64(len(frame)), diskSize(t, ffs, segPath(dir, 3)))

	_, _, err = s.Append(testFrame(t, "after", 1))
	require.NoError(t, err, "the guard is released after the call")
}

// TestStore_ConcurrentAppendsGetDistinctOffsets: 8 goroutines call Append
// directly, with no lock of their own. Every Append either lands at its own
// offset or returns ErrConcurrentWrite; none hands out an offset twice, and
// the file holds exactly the frames that succeeded (ARCHITECTURE §6).
func TestStore_ConcurrentAppendsGetDistinctOffsets(t *testing.T) {
	t.Parallel()
	const goroutines, perGoroutine = 8, 300
	s, ffs, dir := newTestStore(t)
	require.NoError(t, s.CreateActive(1))

	type landed struct {
		off   int64
		frame []byte
	}
	results := make([][]landed, goroutines)
	var refused atomic.Int64
	start := make(chan struct{})
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Go(func() {
			<-start
			for i := range perGoroutine {
				frame := testFrame(t, fmt.Sprintf("g%d-%d", g, i), i%testMaxValueSize)
				id, off, err := s.Append(frame)
				if errors.Is(err, ErrConcurrentWrite) {
					refused.Add(1)
					continue
				}
				if assert.NoError(t, err) && assert.Equal(t, uint32(1), id) {
					results[g] = append(results[g], landed{off: off, frame: frame})
				}
			}
		})
	}
	close(start)
	wg.Wait()

	offsets := make(map[int64]bool)
	var total int64
	for _, rs := range results {
		for _, r := range rs {
			assert.False(t, offsets[r.off], "offset %d handed out twice", r.off)
			offsets[r.off] = true
			total += int64(len(r.frame))
			requireReadable(t, s, 1, r.off, r.frame)
		}
	}
	t.Logf("appends: %d landed, %d refused", len(offsets), refused.Load())
	assert.Equal(t, int64(goroutines*perGoroutine), int64(len(offsets))+refused.Load())
	assert.Equal(t, total, diskSize(t, ffs, segPath(dir, 1)), "the file holds exactly the landed frames")
	assert.True(t, s.Writable())
}

// storedFrame is a frame and where the Store put it.
type storedFrame struct {
	id    uint32
	off   int64
	frame []byte
}

// TestStore_ConcurrentReadAppendDrop: readers race a dropper and a writer.
// Every read returns the written bytes or ErrSegmentNotFound, never a read on
// a closed file (ARCHITECTURE §6). Runs on OSFS so a closed fd would show.
func TestStore_ConcurrentReadAppendDrop(t *testing.T) {
	t.Parallel()
	const (
		sealedFiles  = 8
		perFile      = 16
		activeFrames = 200
		readers      = 4
		minReads     = 300
	)
	rng := testRand(t)
	dir := t.TempDir()
	s := NewStore(vfs.OSFS{}, dir)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	require.NoError(t, s.CreateActive(1))
	var sealed []storedFrame
	for id := uint32(1); id <= sealedFiles; id++ {
		for j := range perFile {
			frame := testFrame(t, fmt.Sprintf("s%d-%d", id, j), rng.IntN(testMaxValueSize+1))
			sealed = append(sealed, storedFrame{id: id, off: appendFrame(t, s, frame, id), frame: frame})
		}
		require.NoError(t, s.Roll(id+1))
	}
	const activeID = sealedFiles + 1

	// The writer sets active[i].off, then publishes i+1; readers stay below it.
	active := make([]storedFrame, activeFrames)
	for i := range active {
		active[i] = storedFrame{id: activeID, frame: testFrame(t, fmt.Sprintf("a%d", i), rng.IntN(testMaxValueSize+1))}
	}
	var published atomic.Int64

	dropOrder := make([]uint32, 0, sealedFiles)
	for _, i := range rng.Perm(sealedFiles) {
		dropOrder = append(dropOrder, uint32(i+1))
	}
	readerSeeds := make([]uint64, readers)
	for i := range readerSeeds {
		readerSeeds[i] = rng.Uint64()
	}

	start := make(chan struct{})
	var dropsDone atomic.Bool
	var hits, misses atomic.Int64
	var wg sync.WaitGroup

	wg.Go(func() { // writer
		<-start
		for i := range active {
			id, off, err := s.Append(active[i].frame)
			if !assert.NoError(t, err) || !assert.Equal(t, uint32(activeID), id) {
				return
			}
			active[i].off = off
			published.Store(int64(i + 1))
		}
	})
	wg.Go(func() { // dropper: one or two files per call
		defer dropsDone.Store(true)
		<-start
		for i := 0; i < len(dropOrder); {
			ids := dropOrder[i:min(i+1+i%2, len(dropOrder))]
			if !assert.NoError(t, s.Drop(ids)) {
				return
			}
			i += len(ids)
		}
	})
	for _, seed := range readerSeeds {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(seed, seed>>1))
			<-start
			for n := 0; n < minReads || !dropsDone.Load(); n++ {
				if k := published.Load(); k > 0 && r.IntN(2) == 0 {
					a := active[r.Int64N(k)]
					got, err := s.ReadAt(a.id, a.off, int64(len(a.frame)))
					if !assert.NoError(t, err) || !assert.Equal(t, a.frame, got) {
						return
					}
					continue
				}
				x := sealed[r.IntN(len(sealed))]
				got, err := s.ReadAt(x.id, x.off, int64(len(x.frame)))
				if err != nil {
					if !assert.ErrorIs(t, err, ErrSegmentNotFound) {
						return
					}
					misses.Add(1)
					continue
				}
				if !assert.Equal(t, x.frame, got) {
					return
				}
				hits.Add(1)
			}
		})
	}
	close(start)
	wg.Wait()
	t.Logf("sealed reads: %d served, %d after drop", hits.Load(), misses.Load())

	// Final: sealed files gone, appends readable, accounting matches disk.
	for _, x := range sealed {
		_, err := s.ReadAt(x.id, x.off, int64(len(x.frame)))
		require.ErrorIs(t, err, ErrSegmentNotFound)
	}
	var end int64
	for _, a := range active {
		assert.Equal(t, end, a.off)
		end += int64(len(a.frame))
		got, err := s.ReadAt(a.id, a.off, int64(len(a.frame)))
		require.NoError(t, err)
		assert.Equal(t, a.frame, got)
	}
	assert.Equal(t, end, s.DiskBytes())
	assert.Equal(t, end, diskSize(t, vfs.OSFS{}, segPath(dir, activeID)))
	assert.Equal(t, []string{SegmentName(activeID)}, listDir(t, vfs.OSFS{}, dir))
}
