package index

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The compaction swap (DD 2.5.5). Names contain "Compact" so the G5
// verification command runs them.

// compactCond is the compactor's swap condition for output file m.
func compactCond(m uint32) func(Entry) bool {
	return func(cur Entry) bool { return cur.FileID < m }
}

// TestKeyDir_CompactSwapSkipsNewerAndDeletedKeys (DD 2.5.5): a key still in
// an input file moves to the output; a key rewritten during the merge or
// deleted during it keeps its state, and an absent key is never inserted.
func TestKeyDir_CompactSwapSkipsNewerAndDeletedKeys(t *testing.T) {
	t.Parallel()
	const m = 5
	kd := New()
	kd.Put([]byte("old"), entry(2, 40))
	kd.Put([]byte("rewritten"), entry(m+1, 0)) // a Put during the merge
	kd.Put([]byte("other"), entry(3, 10))

	items := []Swap{
		{Key: []byte("old"), Entry: entry(m, 100)},
		{Key: []byte("rewritten"), Entry: entry(m, 200)},
		{Key: []byte("deleted"), Entry: entry(m, 300)}, // a Delete during the merge
	}
	n, err := kd.UpdateIfBatch(items, compactCond(m))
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

// TestKeyDir_CompactSwapBatchLimit (DD 2.5.5): MaxBatch items are applied
// under one call; one more is refused and changes nothing.
func TestKeyDir_CompactSwapBatchLimit(t *testing.T) {
	t.Parallel()
	kd := New()
	items := make([]Swap, MaxBatch+1)
	for i := range items {
		key := []byte("k" + strconv.Itoa(i))
		kd.Put(key, entry(1, int64(i)))
		items[i] = Swap{Key: key, Entry: entry(9, int64(i))}
	}

	n, err := kd.UpdateIfBatch(items, compactCond(9))
	require.ErrorIs(t, err, ErrBatchTooLarge)
	assert.Zero(t, n)
	got, _ := kd.Get([]byte("k0"))
	assert.Equal(t, entry(1, 0), got, "a refused batch changes nothing")

	n, err = kd.UpdateIfBatch(items[:MaxBatch], compactCond(9))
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
	n, err := kd.UpdateIfBatch([]Swap{{Key: key, Entry: entry(2, 0)}}, compactCond(2))
	require.NoError(t, err)
	require.Equal(t, 1, n)
	key[0] = 'x'
	got, ok := kd.Get([]byte("abc"))
	require.True(t, ok)
	assert.Equal(t, entry(2, 0), got)
	_, ok = kd.Get([]byte("xbc"))
	assert.False(t, ok)
}
