package engine

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// everyOp returns every FS and File method SimFS can fail (ARCHITECTURE §11).
func everyOp() []simfs.Op {
	return []simfs.Op{
		simfs.OpCreate, simfs.OpOpen, simfs.OpRemove, simfs.OpRename, simfs.OpList,
		simfs.OpMkdirAll, simfs.OpSyncDir, simfs.OpLock, simfs.OpWrite, simfs.OpReadAt,
		simfs.OpSync, simfs.OpTruncate, simfs.OpSize, simfs.OpClose,
	}
}

// maxCallsPerOp bounds the k loop, so a bug cannot make it run forever.
const maxCallsPerOp = 200

// openFixture builds a directory for Open to recover and returns the history
// a successful Open must serve.
type openFixture struct {
	name  string
	build func(tb testing.TB, fsys *simfs.SimFS) *history
}

func openFixtures() []openFixture {
	return []openFixture{
		{"new directory", func(testing.TB, *simfs.SimFS) *history { return newHistory() }},
		{"data with a stale tmp file and a torn tail", func(tb testing.TB, fsys *simfs.SimFS) *history {
			h, last, _ := buildMultiSegment(tb, fsys, testDir)
			// Longer than a header, so the classifier reads past the stop.
			appendBytes(tb, fsys, testDir, last, []byte(strings.Repeat("t", 3*storage.HeaderSize)))
			writeDataFile(tb, fsys, testDir, tmp(99).String(), false, putRec("x", "unfinished"))
			return h
		}},
	}
}

// changesDisk reports whether a log entry changes the directory or a file.
func changesDisk(entry string) bool {
	for _, op := range []simfs.Op{simfs.OpCreate, simfs.OpRemove, simfs.OpRename, simfs.OpMkdirAll,
		simfs.OpWrite, simfs.OpTruncate} {
		if strings.HasPrefix(entry, string(op)+" ") {
			return true
		}
	}
	return false
}

// TestFault_EveryOpenCallFails reaches every fault point of Open (DD 3.5): for
// each operation it fails the k-th call, k = 1, 2, … until Open succeeds
// without reaching it. After each failure:
//   - Open returns the injected error, never ErrCorrupt, and releases LOCK;
//   - if the log shows Open changed nothing, the directory is byte-identical;
//     otherwise it only made the idempotent repairs of ARCHITECTURE §13 item 3
//     (DD 2.4: delete *.tmp, cut the torn tail, add an empty segment);
//   - the next Open succeeds and serves every acknowledged write.
func TestFault_EveryOpenCallFails(t *testing.T) {
	for _, fx := range openFixtures() {
		for _, op := range everyOp() {
			t.Run(fx.name+"/"+string(op), func(t *testing.T) {
				fired := 0
				for k := 1; k <= maxCallsPerOp; k++ {
					fsys := simfs.New()
					h := fx.build(t, fsys)
					before := snapshot(t, fsys, testDir)
					mark := len(fsys.Log())

					fsys.FailNth(op, k, nil)
					e, err := Open(fsys, testDir, testOptions(limits{}))
					if fsys.Disarm(op) {
						// Open finished before its k-th call of op.
						require.NoError(t, err, "k=%d: no fault fired", k)
						require.NoError(t, e.Close())
						t.Logf("%s: %d calls, each failed once", op, fired)
						return
					}
					fired++
					require.Error(t, err, "k=%d: the fault fired, so Open must fail", k)
					require.ErrorIs(t, err, simfs.ErrInjected, "k=%d", k)
					require.NotErrorIs(t, err, ErrCorrupt, "k=%d: an I/O error is not corruption", k)
					if _, lerr := fsys.List(testDir); lerr == nil {
						requireLockFree(t, fsys, testDir) // else Open failed before creating it
					}

					after := snapshot(t, fsys, testDir)
					if !openChangedDisk(fsys.Log()[mark:]) {
						assert.Equal(t, before, after, "k=%d: Open changed nothing, so the directory is identical", k)
					}
					checkRemovedRanges(t, before, after)

					h.check(t, reopen(t, fsys, fsys, testDir, testOptions(limits{})))
				}
				require.Failf(t, "loop did not end", "%s: Open still reached call %d", op, maxCallsPerOp)
			})
		}
	}
}

// openChangedDisk reports whether any logged call changed the directory or a
// file.
func openChangedDisk(entries []string) bool {
	for _, e := range entries {
		if changesDisk(e) {
			return true
		}
	}
	return false
}
