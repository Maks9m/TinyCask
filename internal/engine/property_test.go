package engine

import (
	"bytes"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Property-based tests of DD 3.4 (properties 2 and 3) with rapid. A failing
// case is shrunk and saved under testdata/rapid/<TestName>/, and every saved
// case is replayed before new ones on the next run. Re-run one with
// -rapid.seed=<seed> or -rapid.failfile=<file>, as the failure message says.

// rapidTB lets the shared testing.TB helpers report through a *rapid.T, so a
// failing helper fails the rapid case (and gets shrunk) instead of the whole
// test. The embedded TB serves only what rapid.T lacks (Name, TempDir…).
type rapidTB struct {
	testing.TB
	rt *rapid.T
}

func (r rapidTB) Helper()                           {}
func (r rapidTB) Cleanup(f func())                  { r.rt.Cleanup(f) }
func (r rapidTB) Log(args ...any)                   { r.rt.Log(args...) }
func (r rapidTB) Logf(format string, args ...any)   { r.rt.Logf(format, args...) }
func (r rapidTB) Error(args ...any)                 { r.rt.Error(args...) }
func (r rapidTB) Errorf(format string, args ...any) { r.rt.Errorf(format, args...) }
func (r rapidTB) Fatal(args ...any)                 { r.rt.Fatal(args...) }
func (r rapidTB) Fatalf(format string, args ...any) { r.rt.Fatalf(format, args...) }
func (r rapidTB) Fail()                             { r.rt.Fail() }
func (r rapidTB) FailNow()                          { r.rt.FailNow() }
func (r rapidTB) Failed() bool                      { return r.rt.Failed() }

// propKeys is the small key set the properties draw from, so keys repeat
// and get overwritten and deleted.
const propKeys = 6

// propOp is one acknowledged write: exactly one record in the log.
type propOp struct {
	key   string
	value []byte
	del   bool
}

// replay is the reference model (a map) after ops.
func replay(ops []propOp) map[string][]byte {
	m := make(map[string][]byte)
	for _, op := range ops {
		if op.del {
			delete(m, op.key)
		} else {
			m[op.key] = op.value
		}
	}
	return m
}

// drawHistory runs 1..40 random PUTs and DELETEs on e over the keys of
// propKeyNames, with values from propValue, and returns the acknowledged
// ones in order. A DELETE is drawn only for a live key, so every
// acknowledged op writes one record. A PUT above e's key or value limit is
// refused with its error and writes nothing (DD 2.8.2). At least one op is
// acknowledged.
func drawHistory(t *rapid.T, e *Engine) []propOp {
	n := rapid.IntRange(1, 40).Draw(t, "ops")
	keys := propKeyNames(e.opts.MaxKeySize)
	var ops []propOp
	for range n {
		key := keys[rapid.IntRange(0, propKeys-1).Draw(t, "key")]
		if _, live := replay(ops)[key]; live && rapid.Bool().Draw(t, "delete") {
			require.NoError(t, e.Delete([]byte(key)))
			ops = append(ops, propOp{key: key, del: true})
			continue
		}
		value := propValue(t, e.opts.MaxValueSize)
		err := e.Put([]byte(key), value)
		switch {
		case len(key) > int(e.opts.MaxKeySize):
			require.ErrorIs(t, err, ErrKeyTooLarge)
		case len(value) > int(e.opts.MaxValueSize):
			require.ErrorIs(t, err, ErrValueTooLarge)
		default:
			require.NoError(t, err)
			ops = append(ops, propOp{key: key, value: value})
		}
	}
	if len(ops) == 0 { // every Put was refused: write one that fits
		require.NoError(t, e.Put([]byte(keys[0]), []byte("closing")))
		ops = append(ops, propOp{key: keys[0], value: []byte("closing")})
	}
	return ops
}

// recordOffsets returns where each record of a data file starts.
func recordOffsets(t *rapid.T, data []byte) []int64 {
	sc := storage.NewScanner(bytes.NewReader(data), int64(len(data)), storage.ScanOptions{})
	var offs []int64
	for sc.Next() {
		offs = append(offs, sc.RecordOffset())
	}
	require.NoError(t, sc.Err())
	return offs
}

// damageTarget is the byte a property damages.
type damageTarget struct {
	file string // base name
	off  int64
}

// drawIndex draws from [0, n). rapid favors small numbers, so it counts from
// either end: the newest records and the last bytes get drawn as often as
// the oldest and the first.
func drawIndex(t *rapid.T, n int64, label string) int64 {
	i := rapid.Int64Range(0, n-1).Draw(t, label)
	if rapid.Bool().Draw(t, label+" from the end") {
		return n - 1 - i
	}
	return i
}

// drawDamage picks one record of any data file in testDir, then one byte of
// it: so every file, every record and every field can be hit.
func drawDamage(t *rapid.T, tb testing.TB, fsys vfs.FS) damageTarget {
	type span struct {
		file       string
		start, end int64
	}
	var spans []span
	for _, name := range dataFiles(tb, fsys, testDir) {
		data := readFile(tb, fsys, filepath.Join(testDir, name))
		offs := append(recordOffsets(t, data), int64(len(data)))
		for i := range len(offs) - 1 {
			spans = append(spans, span{file: name, start: offs[i], end: offs[i+1]})
		}
	}
	require.NotEmpty(t, spans)
	s := spans[drawIndex(t, int64(len(spans)), "damaged record")]
	return damageTarget{file: s.file, off: s.start + drawIndex(t, s.end-s.start, "damaged byte")}
}

// propOptions are test options with drawn key and value limits
// (propLimits) and a drawn segment size, so a history of a few dozen
// records spans several segments; a record larger than a segment gets one
// of its own.
func propOptions(t *rapid.T) Options {
	return testOptions(propLimits().Draw(t, "limits"),
		withSegmentSize(rapid.Int64Range(64, 1024).Draw(t, "segment size")))
}

// propKeysOf are the keys drawHistory draws from on e.
func propKeysOf(e *Engine) []string { return propKeyNames(e.opts.MaxKeySize) }

// TestProperty_GetNeverReturnsForeignBytes is DD 3.4 property 2: after any
// byte of any data file changes, Get returns the model's value or ErrCorrupt
// for a live key (DD 2.3.2.4), and ErrKeyNotFound for any other.
func TestProperty_GetNeverReturnsForeignBytes(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		tb := rapidTB{TB: t, rt: rt}
		fsys := simfs.New()
		e, err := Open(fsys, testDir, propOptions(rt))
		require.NoError(rt, err)
		rt.Cleanup(func() { require.NoError(rt, e.Close()) })
		model := replay(drawHistory(rt, e))

		d := drawDamage(rt, tb, fsys)
		flipByte(tb, fsys, testDir, d.file, d.off)

		for _, key := range propKeysOf(e) {
			got, err := e.Get([]byte(key))
			want, live := model[key]
			switch {
			case !live:
				require.ErrorIs(rt, err, ErrKeyNotFound, key)
			case err != nil:
				require.ErrorIs(rt, err, ErrCorrupt, "%s: damaged %s at %d", key, d.file, d.off)
			default:
				require.True(rt, bytes.Equal(want, got), "%s: foreign bytes after damage to %s at %d", key, d.file, d.off)
			}
		}
	})
}

// TestProperty_RecoveryDecidesByDamageLocation is DD 3.4 property 3: a
// changed byte in any file but the newest, or before the last record of the
// newest, fails Open with ErrCorrupt and leaves the disk unchanged; a
// changed byte in the newest segment's last record cuts exactly that record
// (DD 2.4.4, DD 2.4.5).
func TestProperty_RecoveryDecidesByDamageLocation(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		tb := rapidTB{TB: t, rt: rt}
		fsys := simfs.New()
		opts := propOptions(rt)
		e, err := Open(fsys, testDir, opts)
		require.NoError(rt, err)
		ops := drawHistory(rt, e)
		require.NoError(rt, e.Close())

		files := dataFiles(tb, fsys, testDir)
		newest := files[len(files)-1]
		newestOffs := recordOffsets(rt, readFile(tb, fsys, filepath.Join(testDir, newest)))
		require.NotEmpty(rt, newestOffs, "the active segment at Close holds the last op")
		lastRecord := newestOffs[len(newestOffs)-1]

		d := drawDamage(rt, tb, fsys)
		flipByte(tb, fsys, testDir, d.file, d.off)
		where := fmt.Sprintf("damaged %s at %d (newest %s, last record at %d)", d.file, d.off, newest, lastRecord)

		if d.file != newest || d.off < lastRecord {
			before := snapshot(tb, fsys, testDir)
			_, err := Open(fsys, testDir, opts)
			require.ErrorIs(rt, err, ErrCorrupt, where)
			assert.Equal(rt, before, snapshot(tb, fsys, testDir), "%s: a failed Open changes nothing on disk", where)
			return
		}

		e2 := reopen(tb, fsys, fsys, testDir, opts)
		assert.Equal(rt, lastRecord, fileSize(tb, fsys, testDir, newest), "%s: exactly the last record is cut", where)
		model := replay(ops[:len(ops)-1])
		for _, key := range propKeysOf(e2) {
			got, err := e2.Get([]byte(key))
			if want, live := model[key]; live {
				require.NoError(rt, err, where)
				require.True(rt, bytes.Equal(want, got), "%s: key %s", where, key)
			} else {
				require.ErrorIs(rt, err, ErrKeyNotFound, "%s: key %s", where, key)
			}
		}
	})
}
