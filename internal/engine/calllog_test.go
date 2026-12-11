package engine

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Fault tests name the call to fail by the entry it logs in the simulator's
// call log (SimFS.Log), found in a dry run of the same operation, instead of
// a hand-counted ordinal: an fsync added to a merge moves the ordinals, not
// the entries.

// call names one entry of a log taken from a mark.
type call struct {
	// entry is the logged entry ("sync seg_0000000003.data"); with a
	// trailing "*", any entry with that prefix.
	entry string
	// after, if set, skips every entry up to the first one equal to it.
	after string
	// last picks the last match instead of the first.
	last bool
}

func (c call) matches(entry string) bool {
	if prefix, ok := strings.CutSuffix(c.entry, "*"); ok {
		return strings.HasPrefix(entry, prefix)
	}
	return entry == c.entry
}

// loggedBy returns the log entries that run adds to fsys's log.
func loggedBy(fsys *simfs.SimFS, run func()) []string {
	mark := len(fsys.Log())
	run()
	return fsys.Log()[mark:]
}

// ordinal returns the op and n for FailNth(op, n), armed at the mark of
// ops, that fail the call c names: the op is the entry's first word, and n
// counts the entries of that op up to and including it.
func ordinal(t testing.TB, ops []string, c call) (simfs.Op, int) {
	t.Helper()
	from := 0
	if c.after != "" {
		i := slices.Index(ops, c.after)
		require.GreaterOrEqual(t, i, 0, "no %q in %v", c.after, ops)
		from = i + 1
	}
	at := -1
	for i := from; i < len(ops); i++ {
		if c.matches(ops[i]) {
			at = i
			if !c.last {
				break
			}
		}
	}
	require.GreaterOrEqual(t, at, 0, "no %q after %q in %v", c.entry, c.after, ops)
	op, _, _ := strings.Cut(ops[at], " ")
	n := 0
	for _, entry := range ops[:at+1] {
		if strings.HasPrefix(entry, op+" ") {
			n++
		}
	}
	return simfs.Op(op), n
}

// logEntryField returns field i (0 is the op) of the first entry with prefix.
func logEntryField(t testing.TB, ops []string, prefix string, i int) string {
	t.Helper()
	for _, entry := range ops {
		if strings.HasPrefix(entry, prefix) {
			fields := strings.Fields(entry)
			require.Greater(t, len(fields), i, "entry %q", entry)
			return fields[i]
		}
	}
	require.Failf(t, "no log entry", "no %q in %v", prefix, ops)
	return ""
}

// The helper counts from the mark and by the entry's own op.
func TestOrdinal_CountsFromTheMarkByOp(t *testing.T) {
	t.Parallel()
	ops := []string{"sync a", "write a", "sync b", "rename a c", "sync c", "syncdir d", "sync c"}
	cases := []struct {
		c    call
		op   simfs.Op
		want int
	}{
		{call{entry: "sync b"}, simfs.OpSync, 2},
		{call{entry: "sync c"}, simfs.OpSync, 3},
		{call{entry: "sync c", last: true}, simfs.OpSync, 4},
		{call{entry: "sync *", after: "rename a c"}, simfs.OpSync, 3},
		{call{entry: "syncdir *"}, simfs.OpSyncDir, 1},
		{call{entry: "write a"}, simfs.OpWrite, 1},
	}
	for _, tc := range cases {
		op, n := ordinal(t, ops, tc.c)
		assert.Equal(t, tc.op, op, "%+v", tc.c)
		assert.Equal(t, tc.want, n, "%+v", tc.c)
	}
	assert.Equal(t, "c", logEntryField(t, ops, "rename a", 2))
}
