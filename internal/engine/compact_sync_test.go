package engine

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCrash_CompactWriteDuringCopyThenPowerLoss (DD 2.5.3, DD 2.5.5,
// DD 2.7.1): under SyncInterval a full merge drops the old PUT of a key
// that a write made during the copy replaced, and the old PUT of a key it
// deleted. Those newer records lie unsynced in the active segment, so the
// merge fsyncs it before the commit. After a power loss right after the
// merge no key vanishes: each holds its new value, and the deleted one is
// absent. The "roll" case writes enough during the copy to seal the
// segment the merge's roll created (sealed implies synced, DD 2.7.2), so
// the fsync then covers a segment that became active meanwhile.
func TestCrash_CompactWriteDuringCopyThenPowerLoss(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra int // filler writes during the copy, to roll the active segment
	}{
		{"no roll during copy", 0},
		{"roll during copy", 40},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fsys := simfs.New()
			opts := testOptions(limits{}, withSync(SyncInterval)) // no tick: nothing synced before the merge
			h := buildCompactable(t, fsys, opts)
			var e *Engine
			opts.hooks.afterCopy = func() {
				h.put(t, e, "key-00", "during-copy-"+strings.Repeat("n", 40))
				h.del(t, e, "key-10")
				for i := range tc.extra {
					h.put(t, e, numKey(100+i%5), compactValue(i))
				}
			}
			var err error
			e, err = Open(fsys, testDir, opts)
			require.NoError(t, err)
			before := activeID(t, e)

			require.NoError(t, e.Compact(context.Background()))
			if tc.extra > 0 {
				assert.Greater(t, activeID(t, e), before+1, "the active segment rolled during the copy")
			}
			fsys.Crash()
			require.Error(t, e.Close())
			fsys.Restart(simfs.LoseUnsynced)

			opts.hooks.afterCopy = nil
			e = reopen(t, fsys, fsys, testDir, opts)
			h.check(t, e)
		})
	}
}

// TestCompact_SyncAlwaysSkipsActiveFsync (DD 2.5.3): under SyncAlways the
// KeyDir points only at synced records, so the merge does not fsync the
// new active segment before the commit.
func TestCompact_SyncAlwaysSkipsActiveFsync(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	opts.Sync = SyncAlways
	h := buildCompactable(t, fsys, opts)
	e := openTest(t, fsys, opts)
	m := activeID(t, e) + 1
	mark := len(fsys.Log())

	require.NoError(t, e.Compact(context.Background()))
	ops := fsys.Log()[mark:]
	rename := slices.Index(ops, "rename "+mergedTmpName(m)+" "+mergedName(m))
	require.GreaterOrEqual(t, rename, 0, "%v", ops)
	for _, op := range ops[:rename] {
		assert.NotEqual(t, "sync "+storage.SegmentName(m+1), op, "no fsync of the new active segment")
	}
	h.check(t, e)
}
