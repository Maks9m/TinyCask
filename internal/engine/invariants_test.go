package engine

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"hash/crc32"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// logRecord is where the checker found a key's last record.
type logRecord struct {
	typ         storage.RecordType
	fileID      uint32
	valueOffset int64
	valueSize   uint32
}

// checkerRecord is one record decoded by checkerDecode.
type checkerRecord struct {
	typ       storage.RecordType
	key       []byte
	valueSize uint32
	size      int // whole frame
}

// checkerDecode decodes the record at buf[off:] by the DD 2.2.1 rules alone.
// It shares no code with the production codec and has no size limits, so
// the checker does not depend on what it checks (DD 3.4, "Додатково" 3).
// ok is false if no whole valid record starts at off.
func checkerDecode(buf []byte, off int) (rec checkerRecord, ok bool) {
	const header = headerSize // CRC, timestamp, type, key size, value size
	if off < 0 || len(buf)-off < header {
		return checkerRecord{}, false
	}
	b := buf[off:]
	typ := storage.RecordType(b[12])
	keySize := binary.LittleEndian.Uint32(b[13:])
	valueSize := binary.LittleEndian.Uint32(b[17:])
	switch {
	case typ != storage.TypePut && typ != storage.TypeDelete,
		keySize == 0,
		typ == storage.TypeDelete && valueSize != 0:
		return checkerRecord{}, false
	}
	size := int64(header) + int64(keySize) + int64(valueSize)
	if size > int64(len(b)) {
		return checkerRecord{}, false
	}
	if crc32.ChecksumIEEE(b[4:size]) != binary.LittleEndian.Uint32(b) {
		return checkerRecord{}, false
	}
	return checkerRecord{
		typ:       typ,
		key:       b[header : header+int64(keySize)],
		valueSize: valueSize,
		size:      int(size),
	}, true
}

// The checker's own offset arithmetic, written from DD 2.2.1 rather than
// taken from storage, so a wrong formula shared by the code and the checker
// cannot pass: the value starts after the header and the key, and
// RecordSize = 21 + len(Key) + ValueSize.

func checkerValueOffset(recordOffset int64, keyLen int) int64 {
	return recordOffset + headerSize + int64(keyLen)
}

func checkerRecordOffset(valueOffset int64, keyLen int) int64 {
	return valueOffset - headerSize - int64(keyLen)
}

func checkerRecordSize(keyLen int, valueSize uint32) int64 {
	return headerSize + int64(keyLen) + int64(valueSize)
}

// checkInvariants re-reads dir independently and checks e against it:
//
//   - no *.tmp or superseded file remains;
//   - every data file decodes cleanly to its end (torn tail already cut);
//   - KeyDir holds exactly the keys whose last record (by FileID, offset) is
//     a PUT, each pointing at that record;
//   - every entry reads back with a valid CRC, type PUT and the same key;
//   - liveBytes and diskBytes match the files.
//
// Call with the engine open and idle, after every reopen.
func checkInvariants(tb testing.TB, fsys vfs.FS, dir string, e *Engine) {
	tb.Helper()
	files := checkerFiles(tb, fsys, dir)

	last := make(map[string]logRecord)
	var diskBytes int64
	for _, name := range files {
		diskBytes += scanInto(tb, fsys, dir, name, last)
	}

	var liveKeys int
	var liveBytes int64
	for key, rec := range last {
		entry, ok := e.keydir.Get([]byte(key))
		if rec.typ == storage.TypeDelete {
			assert.False(tb, ok, "key %q: last record is a tombstone but KeyDir has it", key)
			continue
		}
		liveKeys++
		liveBytes += checkerRecordSize(len(key), rec.valueSize)
		if !assert.True(tb, ok, "key %q: last record is a PUT but KeyDir lacks it", key) {
			continue
		}
		assert.Equal(tb, rec.fileID, entry.FileID, "key %q: FileID", key)
		assert.Equal(tb, rec.valueOffset, entry.ValueOffset, "key %q: ValueOffset", key)
		assert.Equal(tb, rec.valueSize, entry.ValueSize, "key %q: ValueSize", key)
		readBack(tb, fsys, dir, key, entry.FileID, entry.ValueOffset, entry.ValueSize)
	}
	// With every expected key present, equal sizes mean KeyDir has no extras.
	assert.Equal(tb, liveKeys, e.keydir.Len(), "KeyDir size vs keys whose last record is a PUT")
	assert.Equal(tb, liveBytes, e.liveBytes.Load(), "liveBytes vs records KeyDir should point at")
	assert.Equal(tb, diskBytes, e.diskBytes.Load(), "diskBytes vs data file sizes")
}

// checkerFiles lists dir's data files in replay order and asserts that
// recovery left no *.tmp, no superseded data file, no two files with
// overlapping intervals or a shared ID, and no hint without its data file
// (DD 2.4.2). Hint files are not returned: the checker always reads the
// data files themselves.
func checkerFiles(tb testing.TB, fsys vfs.FS, dir string) []storage.FileName {
	tb.Helper()
	var files, hints, outputs []storage.FileName
	for _, base := range mustList(tb, fsys, dir) {
		name, ok, err := storage.ParseFileName(base)
		require.NoError(tb, err)
		if !ok {
			continue
		}
		require.NotContains(tb, []storage.FileKind{
			storage.KindCompactTmp, storage.KindHintTmp, storage.KindSegmentHintTmp,
		}, name.Kind, "%s survived recovery", base)
		switch name.Kind {
		case storage.KindHint, storage.KindSegmentHint:
			hints = append(hints, name)
			continue
		case storage.KindCompact:
			outputs = append(outputs, name)
		}
		files = append(files, name)
	}
	// Restated, not storage.FileName.DataFile: a hint names its data file
	// by the same numbers and the matching kind (DD 2.2.2, DD 2.2.3).
	for _, h := range hints {
		data := h.WithKind(storage.KindCompact)
		if h.Kind == storage.KindSegmentHint {
			data = h.WithKind(storage.KindSegment)
		}
		require.Contains(tb, files, data, "%s survived recovery without its data file", h)
	}
	for _, f := range files {
		for _, c := range outputs {
			require.False(tb, checkerSupersedes(c, f), "%s is superseded by %s", f, c)
		}
	}
	slices.SortFunc(files, func(a, b storage.FileName) int { return cmp.Compare(a.Interval().Lo, b.Interval().Lo) })
	ids := make(map[uint32]bool)
	for i, name := range files {
		require.False(tb, ids[name.ID], "two files share ID %d", name.ID)
		ids[name.ID] = true
		if i > 0 {
			require.Less(tb, files[i-1].Interval().Hi, name.Interval().Lo, "%s and %s overlap", files[i-1], name)
		}
	}
	return files
}

// checkerSupersedes is DD 2.4.2 restated: output c supersedes data file f
// if c has the higher ID and f's interval lies inside c's.
func checkerSupersedes(c, f storage.FileName) bool {
	ci, fi := c.Interval(), f.Interval()
	return c.ID > f.ID && ci.Lo <= fi.Lo && fi.Hi <= ci.Hi
}

// checkCounters recounts every data file's counters from disk (DD 2.5) and
// compares them with the engine's: Size is the file's length, Tomb the
// size of its tombstones, Live the size of the PUTs that are the last
// record of their key. Call it right after Open, which rebuilds the
// counters from scans and hints (DD 2.4.3).
func checkCounters(tb testing.TB, fsys vfs.FS, dir string, e *Engine) {
	tb.Helper()
	files := checkerFiles(tb, fsys, dir)
	want := make(map[uint32]fileCounters, len(files))
	last := make(map[string]logRecord)
	for _, name := range files {
		data := readFile(tb, fsys, filepath.Join(dir, name.String()))
		c := fileCounters{Size: int64(len(data))}
		for off := 0; off < len(data); {
			rec, ok := checkerDecode(data, off)
			require.True(tb, ok, "%s: bad record at offset %d", name, off)
			if rec.typ == storage.TypeDelete {
				c.Tomb += int64(rec.size)
			}
			last[string(rec.key)] = logRecord{typ: rec.typ, fileID: name.ID, valueSize: rec.valueSize}
			off += rec.size
		}
		want[name.ID] = c
	}
	for key, rec := range last {
		if rec.typ == storage.TypePut {
			c := want[rec.fileID]
			c.Live += checkerRecordSize(len(key), rec.valueSize)
			want[rec.fileID] = c
		}
	}
	got := e.files.snapshot()
	for id, c := range got {
		if _, ok := want[id]; !ok {
			assert.Zero(tb, c, "counters of file %d, which is not in the directory", id)
		}
	}
	for id, c := range want {
		assert.Equal(tb, c, got[id], "counters of file %d", id)
	}
}

// scanInto decodes one file from offset 0 with checkerDecode, records each
// key's latest record in last, and returns the file size. A record that
// does not decode fails the test.
func scanInto(tb testing.TB, fsys vfs.FS, dir string, name storage.FileName, last map[string]logRecord) int64 {
	tb.Helper()
	data := readFile(tb, fsys, filepath.Join(dir, name.String()))
	for off := 0; off < len(data); {
		rec, ok := checkerDecode(data, off)
		require.True(tb, ok, "%s must decode cleanly after recovery: bad record at offset %d", name, off)
		last[string(rec.key)] = logRecord{
			typ:         rec.typ,
			fileID:      name.ID,
			valueOffset: checkerValueOffset(int64(off), len(rec.key)),
			valueSize:   rec.valueSize,
		}
		off += rec.size
	}
	return int64(len(data))
}

// readBack reads the record an entry points at straight from the file and
// decodes it with checkerDecode, which verifies the CRC.
func readBack(tb testing.TB, fsys vfs.FS, dir, key string, fileID uint32, valueOffset int64, valueSize uint32) {
	tb.Helper()
	data := readFile(tb, fsys, filepath.Join(dir, fileNameByID(tb, fsys, dir, fileID)))
	off := checkerRecordOffset(valueOffset, len(key))
	size := checkerRecordSize(len(key), valueSize)
	if !assert.True(tb, off >= 0 && off+size <= int64(len(data)), "key %q: entry points outside the file", key) {
		return
	}
	rec, ok := checkerDecode(data[:off+size], int(off))
	if assert.True(tb, ok, "key %q: record must decode with a valid CRC", key) {
		assert.Equal(tb, storage.TypePut, rec.typ, "key %q", key)
		assert.Equal(tb, int(size), rec.size, "key %q: record size", key)
		assert.True(tb, bytes.Equal([]byte(key), rec.key), "key %q: stored key %q", key, rec.key)
	}
}

// fileNameByID finds the segment or compaction output with this ID.
func fileNameByID(tb testing.TB, fsys vfs.FS, dir string, id uint32) string {
	tb.Helper()
	for _, base := range mustList(tb, fsys, dir) {
		name, ok, err := storage.ParseFileName(base)
		require.NoError(tb, err)
		if ok && name.ID == id && name.Readable() {
			return base
		}
	}
	require.Failf(tb, "missing file", "no data file with ID %d in %s", id, dir)
	return ""
}

// checkRemovedRanges compares directory snapshots from before and after an
// Open (ARCHITECTURE §13 item 3, DD 3.4 "Додатково" 1). Recovery may only:
// delete *.tmp and superseded files, cut a suffix holding no whole valid
// record, and add the new, empty active segment. It never rewrites bytes.
func checkRemovedRanges(tb testing.TB, before, after map[string]string) {
	tb.Helper()
	var outputs []storage.FileName
	for base := range before {
		if name, ok := checkerName(tb, base); ok && name.Kind == storage.KindCompact {
			outputs = append(outputs, name)
		}
	}
	superseded := func(f storage.FileName) bool {
		return slices.ContainsFunc(outputs, func(c storage.FileName) bool { return checkerSupersedes(c, f) })
	}
	for base, old := range before {
		name, isData := checkerName(tb, base)
		now, kept := after[base]
		if !kept {
			// A hint holds no data, so recovery may drop any hint it does
			// not trust (DD 2.4.6), as well as *.tmp and superseded files.
			removable := isData && (name.Kind == storage.KindCompactTmp || name.Kind == storage.KindHintTmp ||
				name.Kind == storage.KindHint || name.Kind == storage.KindSegmentHint ||
				name.Kind == storage.KindSegmentHintTmp || superseded(name))
			assert.True(tb, removable, "recovery deleted %s, which is neither *.tmp, a hint nor superseded", base)
			continue
		}
		if !assert.True(tb, strings.HasPrefix(old, now), "recovery rewrote bytes of %s", base) {
			continue
		}
		cut := []byte(old[len(now):])
		for off := range cut {
			if _, ok := checkerDecode(cut, off); ok {
				assert.Failf(tb, "cut a valid record", "%s: the removed range [%d, %d) holds a whole valid record at offset %d",
					base, len(now), len(old), len(now)+off)
				break
			}
		}
	}
	for base, now := range after {
		if _, existed := before[base]; existed {
			continue
		}
		name, ok := checkerName(tb, base)
		assert.True(tb, ok && name.Kind == storage.KindSegment && now == "",
			"recovery may only add the empty active segment, not %s (%d bytes)", base, len(now))
	}
}

// checkerName parses a directory entry; ok is false for a non-data name. A
// malformed data name fails the check: a successful Open never leaves one.
func checkerName(tb testing.TB, base string) (storage.FileName, bool) {
	tb.Helper()
	name, ok, err := storage.ParseFileName(base)
	assert.NoError(tb, err, "malformed data-file name after a successful Open")
	return name, ok && err == nil
}

// checkSynced asserts that every data file's synced size equals its size
// (ARCHITECTURE §13 item 4, DD 3.4 "Додатково" 2): a power loss right after
// Open loses nothing that recovery replayed.
func checkSynced(tb testing.TB, sim *simfs.SimFS, fsys vfs.FS, dir string) {
	tb.Helper()
	// Hints too: a hint is synced before its rename (DD 2.7.2).
	for _, base := range append(dataFiles(tb, fsys, dir), hintFiles(tb, fsys, dir)...) {
		synced, err := sim.SyncedSize(filepath.Join(dir, base))
		require.NoError(tb, err)
		assert.Equal(tb, fileSize(tb, fsys, dir, base), synced, "%s: synced size after Open", base)
	}
}

// DD 2.2.1: the checker's offsets are the document's, by hand: a record at
// offset 100 with a 3-byte key and a 5-byte value has its value at
// 100 + 21 + 3 and is 21 + 3 + 5 bytes long. The production helpers, a
// second reading of the same layout, agree.
func TestInvariants_OffsetsFollowTheRecordLayout(t *testing.T) {
	t.Parallel()
	assert.Equal(t, 21, headerSize)
	assert.Equal(t, int64(124), checkerValueOffset(100, 3))
	assert.Equal(t, int64(100), checkerRecordOffset(124, 3))
	assert.Equal(t, int64(29), checkerRecordSize(3, 5))
	assert.Equal(t, int64(29), recordSize("abc", "vvvvv"))

	assert.Equal(t, storage.HeaderSize, headerSize)
	assert.Equal(t, storage.ValueOffset(100, 3), checkerValueOffset(100, 3))
	assert.Equal(t, storage.RecordOffset(124, 3), checkerRecordOffset(124, 3))
	assert.Equal(t, storage.RecordSize(3, 5), checkerRecordSize(3, 5))
}

func TestInvariants_DetectsMismatch(t *testing.T) {
	// The checker must fail on a wrong engine, or a green reopen test proves
	// nothing. Each case breaks one thing on an otherwise healthy engine.
	tests := []struct {
		name   string
		mutate func(e *Engine)
	}{
		{"missing key", func(e *Engine) { e.keydir.Delete([]byte("a")) }},
		{"resurrected key", func(e *Engine) {
			entry, _ := e.keydir.Get([]byte("a"))
			e.keydir.Put([]byte("gone"), entry)
		}},
		{"stale entry", func(e *Engine) {
			entry, _ := e.keydir.Get([]byte("b"))
			e.keydir.Put([]byte("a"), entry)
		}},
		{"liveBytes drift", func(e *Engine) { e.liveBytes.Add(1) }},
		{"diskBytes drift", func(e *Engine) { e.diskBytes.Add(-1) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e, fsys := openSim(t)
			require.NoError(t, e.Put([]byte("a"), []byte("1")))
			require.NoError(t, e.Put([]byte("b"), []byte("2")))
			require.NoError(t, e.Put([]byte("gone"), []byte("3")))
			require.NoError(t, e.Delete([]byte("gone")))
			checkInvariants(t, fsys, testDir, e)

			tc.mutate(e)
			rec := &recordingTB{TB: t}
			checkInvariants(rec, fsys, testDir, e)
			assert.True(t, rec.failed, "checker missed the broken invariant")
		})
	}
}

// TestInvariants_CountersChecker: checkCounters must notice a drift in any
// of the three counters of a file (DD 2.5).
func TestInvariants_CountersChecker(t *testing.T) {
	for _, field := range []string{"Size", "Live", "Tomb"} {
		t.Run(field, func(t *testing.T) {
			sim := simfs.New()
			writeDataFile(t, sim, testDir, seg(1).String(), true, putRec("a", "1"), putRec("gone", "2"), delRec("gone"))
			e := reopen(t, sim, sim, testDir, testOptions(limits{}))
			c := e.files.of(1)
			switch field {
			case "Size":
				c.Size++
			case "Live":
				c.Live--
			case "Tomb":
				c.Tomb = 0
			}
			rec := &recordingTB{TB: t}
			checkCounters(rec, sim, testDir, e)
			assert.True(t, rec.failed, "checker missed the %s drift", field)
		})
	}
}

// TestInvariants_RemovedRangesChecker: check 3 must accept what recovery may
// do and reject everything else.
func TestInvariants_RemovedRangesChecker(t *testing.T) {
	two := string(encodeRecs(t, putRec("a", "1"), putRec("b", "2")))
	one := two[:recordSize("a", "1")]
	s1, s2, c2, t3 := seg(1).String(), seg(2).String(), compact(1, 1, 2).String(), tmp(1, 2, 3).String()
	tests := []struct {
		name          string
		before, after map[string]string
		wantFail      bool
	}{
		{"nothing changed", map[string]string{s1: two}, map[string]string{s1: two}, false},
		{"garbage tail cut", map[string]string{s1: one + "junk"}, map[string]string{s1: one}, false},
		{"tmp and superseded deleted, active added",
			map[string]string{s1: two, c2: two, t3: one}, map[string]string{c2: two, seg(4).String(): ""}, false},
		{"valid record cut", map[string]string{s1: two}, map[string]string{s1: one}, true},
		{"bytes rewritten", map[string]string{s1: two}, map[string]string{s1: two[:len(two)-1] + "X"}, true},
		{"live file deleted", map[string]string{s1: two, s2: one}, map[string]string{s2: one}, true},
		{"file outside the output's interval deleted",
			map[string]string{s1: two, s2: one, c2: two}, map[string]string{c2: two}, true},
		{"non-empty file added", map[string]string{s1: two}, map[string]string{s1: two, s2: one}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recordingTB{TB: t}
			checkRemovedRanges(rec, tc.before, tc.after)
			assert.Equal(t, tc.wantFail, rec.failed)
		})
	}
}

// TestInvariants_SyncedChecker: check 4 must notice unsynced bytes.
func TestInvariants_SyncedChecker(t *testing.T) {
	fsys := simfs.New()
	writeDataFile(t, fsys, testDir, seg(1).String(), true, putRec("a", "1"))
	rec := &recordingTB{TB: t}
	checkSynced(rec, fsys, fsys, testDir)
	assert.False(t, rec.failed, "a synced file passes")

	appendBytes(t, fsys, testDir, seg(1).String(), []byte("unsynced"))
	checkSynced(rec, fsys, fsys, testDir)
	assert.True(t, rec.failed, "unsynced bytes must be reported")
}

// recordingTB records assertion failures instead of failing the real test.
// Only the methods testify's assert package calls are overridden.
type recordingTB struct {
	testing.TB
	failed bool
}

func (r *recordingTB) Errorf(string, ...any) { r.failed = true }
func (r *recordingTB) Helper()               {}
