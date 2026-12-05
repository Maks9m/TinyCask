package index

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The compaction swap (DD 2.5.5). Names contain "Compact" so the G5
// verification command runs them.

// swapOf builds the swap that moves key from entry from to output m.
func swapOf(key string, from Entry, m uint32, off int64) Swap {
	return Swap{Key: []byte(key), From: from, To: entry(m, off)}
}

// TestKeyDir_CompactSwapSkipsNewerAndDeletedKeys (DD 2.5.5): a key still at
// the copied record moves to the output; a key rewritten during the merge or
// deleted during it keeps its state, and an absent key is never inserted.
func TestKeyDir_CompactSwapSkipsNewerAndDeletedKeys(t *testing.T) {
	t.Parallel()
	const m = 5
	kd := New()
	kd.Put([]byte("old"), entry(2, 40))
	kd.Put([]byte("rewritten"), entry(m+1, 0)) // a Put during the merge
	kd.Put([]byte("other"), entry(3, 10))

	items := []Swap{
		swapOf("old", entry(2, 40), m, 100),
		swapOf("rewritten", entry(2, 80), m, 200),
		swapOf("deleted", entry(3, 30), m, 300), // a Delete during the merge
	}
	n, err := kd.UpdateIfBatch(items, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	got, _ := kd.Get([]byte("old"))
	assert.Equal(t, entry(m, 100), got)
	got, _ = kd.Get([]byte("rewritten"))
	assert.Equal(t, entry(m+1, 0), got, "a Put during the merge wins")
	_, ok := kd.Get([]byte("deleted"))
	assert.False(t, ok, "a Delete during the merge wins: no insert")
	got, _ = kd.Get([]byte("other"))
	assert.Equal(t, entry(3, 10), got, "keys not in the batch are untouched")
	assert.Equal(t, 3, kd.Len())
}

// TestKeyDir_CompactSwapExactMatch (DD 2.5.5): the swap applies only on the
// exact (FileID, ValueOffset) of From. A step does not roll, so a Put made
// during it may land in an active segment whose ID is below the output's:
// the condition "FileID < M" would let the copy overwrite it. A different
// offset in the same file is a different record too.
func TestKeyDir_CompactSwapExactMatch(t *testing.T) {
	t.Parallel()
	const (
		m      = 9 // output, reserved above the active segment
		active = 7 // the active segment: below m
	)
	cases := []struct {
		name    string
		current Entry
		applies bool
	}{
		{"still the copied record", entry(3, 40), true},
		{"put during the step into the active segment below M", entry(active, 0), false},
		{"same file, another offset", entry(3, 90), false},
		{"same offset, another file", entry(4, 40), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			kd := New()
			kd.Put([]byte("k"), tc.current)
			var seen []Swap
			n, err := kd.UpdateIfBatch([]Swap{swapOf("k", entry(3, 40), m, 0)}, func(s Swap) { seen = append(seen, s) })
			require.NoError(t, err)
			got, _ := kd.Get([]byte("k"))
			if tc.applies {
				assert.Equal(t, 1, n)
				assert.Equal(t, entry(m, 0), got)
				assert.Len(t, seen, 1, "onSwap hears of the swap")
				return
			}
			assert.Zero(t, n)
			assert.Equal(t, tc.current, got, "the newer entry wins over the copy")
			assert.Empty(t, seen, "onSwap hears only of swaps that applied")
		})
	}
}

// TestKeyDir_CompactSwapOnSwapRunsUnderLock: onSwap sees each applied item
// in order, so the compactor can sum the bytes it moved (ARCHITECTURE §4).
func TestKeyDir_CompactSwapOnSwapRunsUnderLock(t *testing.T) {
	t.Parallel()
	kd := New()
	kd.Put([]byte("a"), entry(1, 10))
	kd.Put([]byte("b"), entry(2, 20))
	var moved []string
	n, err := kd.UpdateIfBatch([]Swap{
		swapOf("a", entry(1, 10), 5, 0),
		swapOf("b", entry(2, 99), 5, 50), // moved since the copy
		swapOf("c", entry(2, 30), 5, 60), // deleted since the copy
	}, func(s Swap) {
		// A read from here would deadlock: the write lock is held.
		assert.False(t, kd.mu.TryRLock(), "onSwap runs under the write lock")
		moved = append(moved, string(s.Key))
	})
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, []string{"a"}, moved)
}

// TestKeyDir_CompactSwapBatchLimit (DD 2.5.5): MaxBatch items are applied
// under one call; one more is refused and changes nothing.
func TestKeyDir_CompactSwapBatchLimit(t *testing.T) {
	t.Parallel()
	kd := New()
	items := make([]Swap, MaxBatch+1)
	for i := range items {
		key := "k" + strconv.Itoa(i)
		kd.Put([]byte(key), entry(1, int64(i)))
		items[i] = swapOf(key, entry(1, int64(i)), 9, int64(i))
	}

	n, err := kd.UpdateIfBatch(items, nil)
	require.ErrorIs(t, err, ErrBatchTooLarge)
	assert.Zero(t, n)
	got, _ := kd.Get([]byte("k0"))
	assert.Equal(t, entry(1, 0), got, "a refused batch changes nothing")

	n, err = kd.UpdateIfBatch(items[:MaxBatch], nil)
	require.NoError(t, err)
	assert.Equal(t, MaxBatch, n)
	got, _ = kd.Get([]byte("k" + strconv.Itoa(MaxBatch)))
	assert.Equal(t, entry(1, MaxBatch), got, "the item past the batch was not applied")
}

// TestKeyDir_CompactSwapDoesNotRetainKey: the map copies the key, so the
// compactor may reuse its slices after the call.
func TestKeyDir_CompactSwapDoesNotRetainKey(t *testing.T) {
	t.Parallel()
	kd := New()
	kd.Put([]byte("abc"), entry(1, 0))
	key := []byte("abc")
	n, err := kd.UpdateIfBatch([]Swap{{Key: key, From: entry(1, 0), To: entry(2, 0)}}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	key[0] = 'x'
	got, ok := kd.Get([]byte("abc"))
	require.True(t, ok)
	assert.Equal(t, entry(2, 0), got)
	_, ok = kd.Get([]byte("xbc"))
	assert.False(t, ok)
}
