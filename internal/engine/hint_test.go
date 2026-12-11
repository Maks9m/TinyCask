package engine

import (
	"context"
	"encoding/binary"
	"hash/crc32"
	"maps"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/index"
	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Hint files end to end (DD 2.2.2, DD 2.4.6, DD 2.5.4; ARCHITECTURE §5.4
// step 3, §5.5 step 4).

// Hint v2 layout offsets, restated from DD 2.2.2 so these tests do not lean
// on the codec they check.
const (
	hintHdrDataID      = 8
	hintHdrLo          = 12
	hintHdrDataSize    = 20
	hintHdrCRC         = 28
	hintEntType        = 12
	hintEntKeySize     = 13
	hintEntValueSize   = 17
	hintEntValueOffset = 21
	hintTrlCount       = 8
	hintTrlCRC         = 12
)

// buildHinted writes the buildCompactable history, merges it into
// compact_<mergeOutputID>.data with its hint, and closes the engine.
func buildHinted(tb testing.TB, fsys vfs.FS, opts Options) *history {
	tb.Helper()
	h := buildCompactable(tb, fsys, opts)
	e, err := Open(fsys, testDir, opts)
	require.NoError(tb, err)
	require.NoError(tb, e.Compact(context.Background()))
	require.NoError(tb, e.Close())
	require.Contains(tb, hintFiles(tb, fsys, testDir), mergedHintName(mergeOutputID))
	return h
}

// keydirOf returns the KeyDir entries of every key the history touched.
func keydirOf(e *Engine, h *history) map[string]index.Entry {
	out := make(map[string]index.Entry)
	for k := range h.keys() {
		if entry, ok := e.keydir.Get([]byte(k)); ok {
			out[k] = entry
		}
	}
	return out
}

// keys returns every key the history wrote, live or deleted.
func (h *history) keys() map[string]bool {
	out := make(map[string]bool)
	for k := range h.live {
		out[k] = true
	}
	for k := range h.gone {
		out[k] = true
	}
	return out
}

// fullScanKeyDir opens dir with ignoreHints and returns its KeyDir and
// liveBytes: the reference a hint must reproduce (DD 3.4, property 7).
func fullScanKeyDir(tb testing.TB, fsys vfs.FS, opts Options, h *history) (map[string]index.Entry, int64) {
	tb.Helper()
	opts.ignoreHints = true
	e, err := Open(fsys, testDir, opts)
	require.NoError(tb, err)
	defer func() { require.NoError(tb, e.Close()) }()
	return keydirOf(e, h), e.liveBytes.Load()
}

// readCountFS counts ReadAt calls per file base name.
type readCountFS struct {
	vfs.FS
	mu    sync.Mutex
	reads map[string]int
}

func newReadCountFS(fsys vfs.FS) *readCountFS {
	return &readCountFS{FS: fsys, reads: make(map[string]int)}
}

func (c *readCountFS) Open(name string) (vfs.File, error) {
	f, err := c.FS.Open(name)
	if err != nil {
		return nil, err
	}
	return &readCountFile{File: f, fs: c, base: filepath.Base(name)}, nil
}

func (c *readCountFS) count(base string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads[base]
}

func (c *readCountFS) counts() map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return maps.Clone(c.reads)
}

// reopenCounting is reopen with every ReadAt made by Open itself counted per
// file (the checks run on sim, uncounted). The engine keeps the counting FS,
// so later reads show up in fsys.
func reopenCounting(tb testing.TB, sim *simfs.SimFS, opts Options) (e *Engine, atOpen map[string]int, fsys *readCountFS) {
	tb.Helper()
	before := snapshot(tb, sim, testDir)
	fsys = newReadCountFS(sim)
	e, err := Open(fsys, testDir, opts)
	require.NoError(tb, err)
	atOpen = fsys.counts()
	tb.Cleanup(func() { require.NoError(tb, e.Close()) })

	checkInvariants(tb, sim, testDir, e)
	checkCounters(tb, sim, testDir, e)
	checkRemovedRanges(tb, before, snapshot(tb, sim, testDir))
	checkSynced(tb, sim, sim, testDir)
	checkReadOnlyOwner(tb, e)
	return e, atOpen, fsys
}

type readCountFile struct {
	vfs.File
	fs   *readCountFS
	base string
}

func (f *readCountFile) ReadAt(p []byte, off int64) (int, error) {
	f.fs.mu.Lock()
	f.fs.reads[f.base]++
	f.fs.mu.Unlock()
	return f.File.ReadAt(p, off)
}

// TestHint_StartupReadsHintNotDataFile (DD 2.4.3, DD 2.4.6): with a trusted
// hint, Open reads the hint and never the compaction output, and the KeyDir
// equals the one a full scan builds. Get still reads and checks the record.
func TestHint_StartupReadsHintNotDataFile(t *testing.T) {
	sim := simfs.New()
	opts := testOptions(limits{})
	h := buildHinted(t, sim, opts)
	want, wantLive := fullScanKeyDir(t, sim, opts, h)
	require.Contains(t, hintFiles(t, sim, testDir), mergedHintName(mergeOutputID), "ignoreHints leaves the hint")

	e, atOpen, fsys := reopenCounting(t, sim, opts)
	assert.Positive(t, atOpen[mergedHintName(mergeOutputID)], "the hint was read")
	assert.Zero(t, atOpen[mergedName(mergeOutputID)], "the data file was not read at startup")
	assert.Equal(t, want, keydirOf(e, h))
	assert.Equal(t, wantLive, e.liveBytes.Load())
	h.check(t, e)
	assert.Positive(t, fsys.count(mergedName(mergeOutputID)), "Get reads the data file")
}

// TestHint_OnOSFS: the hint written and trusted on the real disk.
func TestHint_OnOSFS(t *testing.T) {
	e, osfs, dir := openOnOSFS(t)
	fillOnOSFS(t, e)
	m := activeID(t, e) + 1
	require.NoError(t, e.Compact(context.Background()))
	require.NoError(t, e.Close())
	assert.Contains(t, mustList(t, osfs, dir), mergedHintName(m))

	fsys := newReadCountFS(osfs)
	e, err := Open(fsys, dir, testOptions(limits{}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	assert.Zero(t, fsys.count(mergedName(m)), "the data file was not read at startup")
	checkInvariants(t, osfs, dir, e)
	assertValue(t, e, "key-00", "overwritten")
}

// hintEdit breaks exactly one trust rule of a hint file's bytes.
type hintEdit func(tb testing.TB, b []byte) []byte

func resealHintHeader(b []byte) {
	binary.LittleEndian.PutUint32(b[hintHdrCRC:], crc32.ChecksumIEEE(b[:hintHdrCRC]))
}

func resealHintTrailer(b []byte) {
	t := b[len(b)-storage.HintTrailerSize:]
	binary.LittleEndian.PutUint32(t[hintTrlCRC:], crc32.ChecksumIEEE(t[:hintTrlCRC]))
}

// firstHintEntry returns the first entry's bytes; the CRC is its first 4.
func firstHintEntry(tb testing.TB, b []byte) []byte {
	tb.Helper()
	e := b[storage.HintHeaderSize:]
	require.GreaterOrEqual(tb, len(e), storage.HintEntryHeaderSize+storage.HintTrailerSize, "the hint has entries")
	keyLen := int(binary.LittleEndian.Uint32(e[hintEntKeySize:]))
	return e[:storage.HintEntryHeaderSize+keyLen]
}

func resealHintEntry(e []byte) {
	binary.LittleEndian.PutUint32(e, crc32.ChecksumIEEE(e[4:]))
}

func flipHintByte(at func(b []byte) int) hintEdit {
	return func(_ testing.TB, b []byte) []byte { b[at(b)] ^= 0x01; return b }
}

// hintTrustRules has one row per trust rule of DD 2.4.6 that a hint's
// bytes can break. The remaining rule, "compact_<Lo>_<Hi>_<M>.data survives
// planning", is TestHint_RecoveryRemovesUntrustedHintFiles.
func hintTrustRules() []struct {
	name string
	edit hintEdit
} {
	return []struct {
		name string
		edit hintEdit
	}{
		{"header magic", flipHintByte(func([]byte) int { return 0 })},
		{"retired v1 magic", func(_ testing.TB, b []byte) []byte {
			copy(b, "TCHINT01")
			resealHintHeader(b)
			return b
		}},
		{"header crc", flipHintByte(func([]byte) int { return hintHdrCRC })},
		{"data file id is not M", func(_ testing.TB, b []byte) []byte {
			binary.LittleEndian.PutUint32(b[hintHdrDataID:], mergeOutputID-1)
			resealHintHeader(b)
			return b
		}},
		{"interval differs from the name", func(_ testing.TB, b []byte) []byte {
			binary.LittleEndian.PutUint32(b[hintHdrLo:], binary.LittleEndian.Uint32(b[hintHdrLo:])+1)
			resealHintHeader(b)
			return b
		}},
		{"unknown entry type", func(tb testing.TB, b []byte) []byte {
			e := firstHintEntry(tb, b)
			e[hintEntType] = 3
			resealHintEntry(e)
			return b
		}},
		{"tombstone entry with a value", func(tb testing.TB, b []byte) []byte {
			e := firstHintEntry(tb, b)
			require.NotZero(tb, binary.LittleEndian.Uint32(e[hintEntValueSize:]), "the first record has a value")
			e[hintEntType] = byte(storage.TypeDelete)
			resealHintEntry(e)
			return b
		}},
		{"data file size differs", func(_ testing.TB, b []byte) []byte {
			size := binary.LittleEndian.Uint64(b[hintHdrDataSize:])
			binary.LittleEndian.PutUint64(b[hintHdrDataSize:], size+1)
			resealHintHeader(b)
			return b
		}},
		{"trailer magic", flipHintByte(func(b []byte) int { return len(b) - storage.HintTrailerSize })},
		{"trailer crc", flipHintByte(func(b []byte) int { return len(b) - 1 })},
		{"entry crc", func(tb testing.TB, b []byte) []byte {
			e := firstHintEntry(tb, b)
			e[len(e)-1] ^= 0x01 // last key byte
			return b
		}},
		{"empty key", func(tb testing.TB, b []byte) []byte {
			e := firstHintEntry(tb, b)
			binary.LittleEndian.PutUint32(e[hintEntKeySize:], 0)
			resealHintEntry(e)
			return b
		}},
		{"entries do not tile the data file", func(tb testing.TB, b []byte) []byte {
			e := firstHintEntry(tb, b)
			off := binary.LittleEndian.Uint64(e[hintEntValueOffset:])
			binary.LittleEndian.PutUint64(e[hintEntValueOffset:], off+1)
			resealHintEntry(e)
			return b
		}},
		{"entry count", func(_ testing.TB, b []byte) []byte {
			t := b[len(b)-storage.HintTrailerSize:]
			binary.LittleEndian.PutUint32(t[hintTrlCount:], binary.LittleEndian.Uint32(t[hintTrlCount:])+1)
			resealHintTrailer(b)
			return b
		}},
		{"cut short", func(_ testing.TB, b []byte) []byte { return b[:len(b)-1] }},
	}
}

// rewriteFile replaces a file's contents durably.
func rewriteFile(tb testing.TB, fsys vfs.FS, path string, data []byte) {
	tb.Helper()
	require.NoError(tb, fsys.Remove(path))
	f, err := fsys.Create(path)
	require.NoError(tb, err)
	_, err = f.Write(data)
	require.NoError(tb, err)
	require.NoError(tb, f.Sync())
	require.NoError(tb, f.Close())
	require.NoError(tb, fsys.SyncDir(filepath.Dir(path)))
}

// TestHint_TrustRules (DD 2.4.6, DD 2.5 "hint never outweighs its data
// file"): breaking any one trust rule rejects the hint: Open logs a
// warning, scans the data file, deletes the hint, and builds exactly the
// KeyDir the good hint built.
func TestHint_TrustRules(t *testing.T) {
	for _, c := range hintTrustRules() {
		t.Run(c.name, func(t *testing.T) {
			sim := simfs.New()
			opts := testOptions(limits{})
			h := buildHinted(t, sim, opts)
			e, err := Open(sim, testDir, opts)
			require.NoError(t, err)
			want, wantLive := keydirOf(e, h), e.liveBytes.Load()
			require.NoError(t, e.Close())

			path := filepath.Join(testDir, mergedHintName(mergeOutputID))
			rewriteFile(t, sim, path, c.edit(t, readFile(t, sim, path)))

			logs := newLogRecorder()
			opts.Logger = logs.logger()
			e, atOpen, _ := reopenCounting(t, sim, opts)
			assert.True(t, logs.has(warnHintRejected), "a warning is logged")
			assert.Positive(t, atOpen[mergedName(mergeOutputID)], "the data file was scanned")
			assert.NotContains(t, mustList(t, sim, testDir), mergedHintName(mergeOutputID), "the hint is deleted")
			assert.Equal(t, want, keydirOf(e, h))
			assert.Equal(t, wantLive, e.liveBytes.Load())
			h.check(t, e)
		})
	}
}

// warnHintRejected is the warning recovery logs for an untrusted hint.
const warnHintRejected = "engine: hint file rejected, scanning its data file instead"

// TestHint_RecoveryRemovesUntrustedHintFiles (DD 2.4.2, DD 2.4.6): a hint
// whose data file does not survive planning (superseded or missing) and
// every .hint.tmp are deleted without being read; the hint of the
// surviving output is still used.
func TestHint_RecoveryRemovesUntrustedHintFiles(t *testing.T) {
	sim := simfs.New()
	opts := testOptions(limits{})
	h := buildHinted(t, sim, opts)
	good := readFile(t, sim, filepath.Join(testDir, mergedHintName(mergeOutputID)))
	strays := []string{
		compact(1, 2, 3).WithKind(storage.KindHint).String(),                              // superseded by merged(M)
		compact(1, mergeOutputID-1, mergeOutputID+40).WithKind(storage.KindHint).String(), // no data file
		mergedHintTmpName(mergeOutputID),                                                  // unfinished
		compact(1, mergeOutputID, mergeOutputID+1).WithKind(storage.KindHintTmp).String(), // unfinished, above every file
	}
	for _, base := range strays {
		writeRaw(t, sim, filepath.Join(testDir, base), good)
	}

	e, atOpen, _ := reopenCounting(t, sim, opts)
	names := mustList(t, sim, testDir)
	for _, base := range strays {
		assert.NotContains(t, names, base)
		assert.Zero(t, atOpen[base], "%s was read", base)
	}
	assert.Contains(t, names, mergedHintName(mergeOutputID))
	assert.Zero(t, atOpen[mergedName(mergeOutputID)], "the surviving hint was used")
	h.check(t, e)
	assert.Greater(t, activeID(t, e), uint32(mergeOutputID+40), "a stray hint's ID is never reused")
}

// writeRaw creates path with data, synced.
func writeRaw(tb testing.TB, fsys vfs.FS, path string, data []byte) {
	tb.Helper()
	f, err := fsys.Create(path)
	require.NoError(tb, err)
	_, err = f.Write(data)
	require.NoError(tb, err)
	require.NoError(tb, f.Sync())
	require.NoError(tb, f.Close())
	require.NoError(tb, fsys.SyncDir(filepath.Dir(path)))
}

// TestHint_StepOrder (DD 2.5.3, DD 2.5.4, DD 2.7.2): the hint is written
// only after the output's rename is durable, synced before its own rename,
// made durable by a SyncDir, and all of that before any input is removed.
func TestHint_StepOrder(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	buildCompactable(t, fsys, opts)
	e := openTest(t, fsys, opts)
	mark := len(fsys.Log())
	require.NoError(t, e.Compact(context.Background()))
	ops := fsys.Log()[mark:]

	dir := "syncdir " + filepath.Base(testDir)
	tmp, final := mergedHintTmpName(mergeOutputID), mergedHintName(mergeOutputID)
	at := func(entry string) int {
		i := indexOf(ops, entry, 0)
		require.GreaterOrEqual(t, i, 0, "missing %q in %v", entry, ops)
		return i
	}
	dataRename := at("rename " + mergedTmpName(mergeOutputID) + " " + mergedName(mergeOutputID))
	dataDurable := indexOf(ops, dir, dataRename)
	create, write, sync, rename := at("create "+tmp), at("write "+tmp), at("sync "+tmp), at("rename "+tmp+" "+final)
	hintDurable := indexOf(ops, dir, rename)
	firstRemove := indexOfPrefix(ops, "remove ")

	assert.Less(t, dataDurable, create, "the hint follows the durable data rename")
	assert.Less(t, create, write)
	assert.Less(t, write, sync)
	assert.Less(t, sync, rename, "fsync before rename")
	assert.Greater(t, hintDurable, rename, "SyncDir after the hint's rename")
	assert.Less(t, hintDurable, firstRemove, "the hint is durable before any input is removed")
}

func indexOf(ops []string, entry string, from int) int {
	for i := from; i < len(ops); i++ {
		if ops[i] == entry {
			return i
		}
	}
	return -1
}

func indexOfPrefix(ops []string, prefix string) int {
	for i, op := range ops {
		if strings.HasPrefix(op, prefix) {
			return i
		}
	}
	return -1
}

// TestFault_CompactHint (DD 2.5.4, DD 2.5.7, DD 2.7.3): a non-sync failure
// while writing the hint leaves the merge complete without a hint, the
// engine writable and a warning logged; a failed fsync of the hint or the
// directory makes the engine read-only. Every key reads back, and a reopen
// (which scans the output when there is no hint) yields the model.
func TestFault_CompactHint(t *testing.T) {
	// Each call is found in the log of a dry run of the same merge.
	dry := simfs.New()
	buildCompactable(t, dry, testOptions(limits{}))
	dryEngine := openTest(t, dry, testOptions(limits{}))
	ops := loggedBy(dry, func() { require.NoError(t, dryEngine.Compact(context.Background())) })
	hintTmp := mergedHintTmpName(mergeOutputID)
	rename := "rename " + hintTmp + " " + mergedHintName(mergeOutputID)

	cases := []struct {
		name     string
		call     call
		partial  int
		readOnly bool
	}{
		{"create", call{entry: "create " + hintTmp}, 0, false},
		{"write", call{entry: "write " + hintTmp}, 0, false},
		{"short write", call{entry: "write " + hintTmp}, 40, false},
		{"close", call{entry: "close " + hintTmp}, 0, false},
		{"rename", call{entry: rename}, 0, false},
		{"sync", call{entry: "sync " + hintTmp}, 0, true},
		{"syncdir after rename", call{entry: "syncdir " + filepath.Base(testDir), after: rename}, 0, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			op, n := ordinal(t, ops, c.call)
			t.Logf("fails %s call %d", op, n)
			fsys := simfs.New()
			opts := testOptions(limits{})
			h := buildCompactable(t, fsys, opts)
			logs := newLogRecorder()
			opts.Logger = logs.logger()
			e, err := Open(fsys, testDir, opts)
			require.NoError(t, err)

			if c.partial > 0 {
				fsys.FailNthPartial(op, n, nil, c.partial)
			} else {
				fsys.FailNth(op, n, nil)
			}
			err = e.Compact(context.Background())
			assert.False(t, fsys.Disarm(op), "the fault fired")
			names := mustList(t, fsys, testDir)
			assert.NotContains(t, names, mergedHintTmpName(mergeOutputID), "no .hint.tmp is left behind")
			assert.Equal(t, c.readOnly, e.Stats().ReadOnly)
			if c.readOnly {
				requireTranslatedIO(t, err, simfs.ErrInjected)
				requireOnlyEngineError(t, err, ErrReadOnly)
			} else {
				require.NoError(t, err, "the merge completes without its hint")
				assert.True(t, logs.has("engine: compaction finished without a hint file"))
				assert.NotContains(t, names, mergedHintName(mergeOutputID))
				assert.Equal(t, uint64(1), e.Stats().Compactions)
				requireCompactedLayoutNoHint(t, fsys, mergeOutputID, mergeOutputID+1)
				h.put(t, e, "after", "fault")
			}
			h.check(t, e)
			require.NoError(t, e.Close())

			e = reopen(t, fsys, fsys, testDir, opts)
			h.check(t, e)
		})
	}
}

// requireCompactedLayoutNoHint is requireCompactedLayout for a merge that
// finished without its hint.
func requireCompactedLayoutNoHint(tb testing.TB, fsys vfs.FS, m uint32, newer ...uint32) {
	tb.Helper()
	want := []string{mergedName(m)}
	for _, id := range newer {
		want = append(want, storage.SegmentName(id))
	}
	require.Equal(tb, want, dataFiles(tb, fsys, testDir))
	require.Empty(tb, hintFiles(tb, fsys, testDir))
}

// TestHint_SecondMergeDropsFirstHint (DD 2.5.6): a merge whose inputs
// include an earlier output deletes that output's hint with it, and the
// next Open uses the new hint.
func TestHint_SecondMergeDropsFirstHint(t *testing.T) {
	sim := simfs.New()
	opts := testOptions(limits{})
	h := buildHinted(t, sim, opts)
	e, err := Open(sim, testDir, opts)
	require.NoError(t, err)
	h.put(t, e, numKey(0), compactValue(3))
	h.del(t, e, numKey(2))
	m := activeID(t, e) + 1
	require.NoError(t, e.Compact(context.Background()))
	requireCompactedLayout(t, sim, m, m+1)
	require.NoError(t, e.Close())

	e, atOpen, _ := reopenCounting(t, sim, opts)
	assert.Zero(t, atOpen[mergedName(m)], "the new hint was used")
	h.check(t, e)
}
