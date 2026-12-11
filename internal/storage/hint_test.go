package storage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Hint codec tests (DD 2.2.2, DD 2.4.6, ARCHITECTURE §3.2). Names contain
// "Hint" so the G6 verification command's filter selects them.

// goldenHintEntries are the entries pinned by testdata/hint_v2.hex: two
// PUT records and a tombstone tiling the 78-byte
// compact_0000000003_0000000005_0000000009.data.
func goldenHintEntries() []HintEntry {
	return []HintEntry{
		{Key: []byte("k1"), Timestamp: 1, Type: TypePut, ValueSize: 5, ValueOffset: 23},
		{Key: []byte("gone"), Timestamp: 2, Type: TypeDelete, ValueSize: 0, ValueOffset: 53},
		{Key: []byte("key2"), Timestamp: 3, Type: TypePut, ValueSize: 0, ValueOffset: 78},
	}
}

const goldenHintDataSize int64 = 78

// goldenHintData is the data file the golden hint describes.
func goldenHintData() FileName { return CompactFile(Interval{Lo: 3, Hi: 5}, 9) }

// collectHint reads data as a hint and returns copies of its entries.
func collectHint(data []byte, dataFile FileName, dataSize int64, chunk int) ([]HintEntry, error) {
	var got []HintEntry
	err := readHint(bytes.NewReader(data), int64(len(data)), dataFile, dataSize, chunk, func(e HintEntry) error {
		e.Key = bytes.Clone(e.Key)
		got = append(got, e)
		return nil
	})
	return got, err
}

// requireHintRule asserts err wraps ErrBadHint because of rule.
func requireHintRule(tb testing.TB, err error, rule hintRule) {
	tb.Helper()
	require.ErrorIs(tb, err, ErrBadHint)
	var he *hintError
	require.ErrorAs(tb, err, &he)
	assert.Equal(tb, rule, he.rule, "error: %v", err)
	assert.Contains(tb, err.Error(), string(rule), "the reason reaches the log")
}

// TestHint_GoldenV2 pins the hint format v2 (DD 2.2.2): HintWriter
// produces exactly the golden bytes, and ReadHint gives back the entries,
// the tombstone included.
func TestHint_GoldenV2(t *testing.T) {
	t.Parallel()
	golden := readGolden(t, "hint_v2.hex")
	var w HintWriter
	for _, e := range goldenHintEntries() {
		require.NoError(t, w.Add(e))
	}
	assert.Equal(t, 3, w.Len())
	assert.Equal(t, golden, w.Finish(goldenHintData(), goldenHintDataSize), "the hint format changed")

	got, err := collectHint(golden, goldenHintData(), goldenHintDataSize, 0)
	require.NoError(t, err)
	assert.Equal(t, goldenHintEntries(), got)
}

// TestHint_RoundTripAnyChunk: random tiling entries, PUTs and tombstones,
// read back the same whatever the chunk size, including chunks smaller
// than one entry.
func TestHint_RoundTripAnyChunk(t *testing.T) {
	t.Parallel()
	rng := testRand(t)
	var (
		want []HintEntry
		w    HintWriter
		next int64
	)
	for range 200 {
		key := make([]byte, 1+rng.IntN(40))
		for i := range key {
			key[i] = byte(rng.Uint32())
		}
		e := HintEntry{Key: key, Timestamp: rng.Uint64(), Type: TypePut, ValueSize: uint32(rng.IntN(100))}
		if rng.IntN(4) == 0 {
			e.Type, e.ValueSize = TypeDelete, 0
		}
		e.ValueOffset = ValueOffset(next, len(key))
		next += RecordSize(len(key), e.ValueSize)
		require.NoError(t, w.Add(e))
		want = append(want, e)
	}
	data := CompactFile(Interval{Lo: 1, Hi: 2}, 3)
	hint := w.Finish(data, next)
	for _, chunk := range []int{1, HintEntryHeaderSize, 50, 4096, DefaultScanChunkSize} {
		got, err := collectHint(hint, data, next, chunk)
		require.NoError(t, err, "chunk %d", chunk)
		assert.Equal(t, want, got, "chunk %d", chunk)
	}
}

// TestHint_EmptyOutput: a merge with nothing to keep writes a 0-byte data
// file and a hint with no entries, which is trusted (DD 2.5.2).
func TestHint_EmptyOutput(t *testing.T) {
	t.Parallel()
	var w HintWriter
	data := CompactFile(Interval{Lo: 4, Hi: 8}, 9)
	hint := w.Finish(data, 0)
	assert.Len(t, hint, HintHeaderSize+HintTrailerSize)
	got, err := collectHint(hint, data, 0, 0)
	require.NoError(t, err)
	assert.Empty(t, got)
}

// hintEdit changes golden hint bytes so that exactly one trust rule breaks.
type hintEdit func(b []byte) []byte

// Offsets in the golden hint.
const (
	goldenEntry1 = HintHeaderSize
	goldenEntry2 = goldenEntry1 + HintEntryHeaderSize + 2
	goldenEntry3 = goldenEntry2 + HintEntryHeaderSize + 4
	goldenTrl    = goldenEntry3 + HintEntryHeaderSize + 4
)

func resealHeader(b []byte) {
	binary.LittleEndian.PutUint32(b[hdrCRC:], crc32.ChecksumIEEE(b[:hdrCRC]))
}

func resealTrailer(b []byte) {
	t := b[len(b)-HintTrailerSize:]
	binary.LittleEndian.PutUint32(t[trlCRC:], crc32.ChecksumIEEE(t[:trlCRC]))
}

func resealEntry(b []byte, off, keyLen int) {
	e := b[off : off+HintEntryHeaderSize+keyLen]
	binary.LittleEndian.PutUint32(e[entCRC:], crc32.ChecksumIEEE(e[entTimestamp:]))
}

// setHeader32 sets a uint32 header field and reseals the header.
func setHeader32(field int, v uint32) hintEdit {
	return func(b []byte) []byte {
		binary.LittleEndian.PutUint32(b[field:], v)
		resealHeader(b)
		return b
	}
}

// setEntry64 sets a uint64 field of the entry at off and reseals it.
func setEntry64(off, field, keyLen int, v uint64) hintEdit {
	return func(b []byte) []byte {
		binary.LittleEndian.PutUint64(b[off+field:], v)
		resealEntry(b, off, keyLen)
		return b
	}
}

// setEntry32 sets a uint32 field of the entry at off and reseals it.
func setEntry32(off, field, keyLen int, v uint32) hintEdit {
	return func(b []byte) []byte {
		binary.LittleEndian.PutUint32(b[off+field:], v)
		resealEntry(b, off, keyLen)
		return b
	}
}

// setEntryType sets the Type byte of the entry at off and reseals it.
func setEntryType(off, keyLen int, v byte) hintEdit {
	return func(b []byte) []byte {
		b[off+entType] = v
		resealEntry(b, off, keyLen)
		return b
	}
}

func flip(off int) hintEdit {
	return func(b []byte) []byte { b[off] ^= 0x01; return b }
}

// trustRuleCases has one row per trust rule of DD 2.4.6 that the codec
// checks (the "data file survives planning" rule is recovery's, tested in
// the engine), plus the ways a file can be cut or padded.
func trustRuleCases() []struct {
	name string
	edit hintEdit
	rule hintRule
} {
	return []struct {
		name string
		edit hintEdit
		rule hintRule
	}{
		{"shorter than header and trailer", func(b []byte) []byte { return b[:HintHeaderSize+HintTrailerSize-1] }, hintShortFile},
		{"header magic", flip(0), hintHeaderMagic},
		{"v1 magic", func(b []byte) []byte {
			// A v1 header is shorter, so its CRC would fail too: the magic
			// is checked first and names the real reason (DD 2.2.2).
			copy(b, hintMagicV1)
			resealHeader(b)
			return b
		}, hintOldVersion},
		{"header crc", flip(hdrCRC), hintHeaderCRC},
		{"header crc covers the data size", flip(hdrDataSize), hintHeaderCRC},
		{"header crc covers the interval", flip(hdrHi), hintHeaderCRC},
		{"data file id", setHeader32(hdrDataID, 10), hintDataID},
		{"interval lo", setHeader32(hdrLo, 2), hintInterval},
		{"interval hi", setHeader32(hdrHi, 6), hintInterval},
		{"data file size", func(b []byte) []byte {
			binary.LittleEndian.PutUint64(b[hdrDataSize:], uint64(goldenHintDataSize+1))
			resealHeader(b)
			return b
		}, hintDataSize},
		{"trailer magic", flip(goldenTrl), hintTrailerMagic},
		{"trailer crc", flip(goldenTrl + trlCRC), hintTrailerCRC},
		{"entry crc", flip(goldenEntry1 + entKey), hintEntryCRC},
		{"entry crc covers the value offset", flip(goldenEntry2 + entValueOffset), hintEntryCRC},
		{"entry crc covers the type", flip(goldenEntry3 + entType), hintEntryCRC},
		{"empty key", setEntry32(goldenEntry1, entKeySize, 2, 0), hintEmptyKey},
		{"type 0", setEntryType(goldenEntry1, 2, 0), hintEntryType},
		{"type 3", setEntryType(goldenEntry3, 4, 3), hintEntryType},
		{"tombstone with a value", setEntry32(goldenEntry2, entValueSize, 4, 1), hintTombValue},
		{"key longer than the file", setEntry32(goldenEntry1, entKeySize, 2, 0xFFFFFFFF), hintShortEntry},
		// One byte past the entries: caught by length before any CRC.
		{"key one byte past the entries", setEntry32(goldenEntry3, entKeySize, 4, 5), hintShortEntry},
		{"first record not at offset 0", setEntry64(goldenEntry1, entValueOffset, 2, 24), hintTiling},
		{"gap between records", setEntry64(goldenEntry2, entValueOffset, 4, 54), hintTiling},
		{"overlapping records", setEntry64(goldenEntry3, entValueOffset, 4, 77), hintTiling},
		{"negative value offset", setEntry64(goldenEntry1, entValueOffset, 2, 1<<63), hintTiling},
		{"record past the data file", setEntry32(goldenEntry3, entValueSize, 4, 1), hintTiling},
		{"records end before the data file", func(b []byte) []byte {
			// Drop entry 3 and fix the count: tiling alone is broken.
			out := append(append([]byte{}, b[:goldenEntry3]...), b[goldenTrl:]...)
			binary.LittleEndian.PutUint32(out[len(out)-HintTrailerSize+trlCount:], 2)
			resealTrailer(out)
			return out
		}, hintTiling},
		{"entry count", func(b []byte) []byte {
			binary.LittleEndian.PutUint32(b[goldenTrl+trlCount:], 4)
			resealTrailer(b)
			return b
		}, hintEntryCount},
		{"garbage before the trailer", func(b []byte) []byte {
			return append(append(append([]byte{}, b[:goldenTrl]...), 0, 0, 0, 0, 0), b[goldenTrl:]...)
		}, hintShortEntry},
		{"cut inside an entry", func(b []byte) []byte {
			// A partial hint whose tail happens to look like a trailer.
			return append(append([]byte{}, b[:goldenEntry2+10]...), b[goldenTrl:]...)
		}, hintShortEntry},
	}
}

// TestHint_TrustRules (DD 2.4.6): breaking any one trust rule rejects the
// hint with ErrBadHint naming that rule, at every chunk size.
func TestHint_TrustRules(t *testing.T) {
	t.Parallel()
	golden := readGolden(t, "hint_v2.hex")
	for _, c := range trustRuleCases() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			data := c.edit(bytes.Clone(golden))
			for _, chunk := range []int{1, 40, 0} {
				_, err := collectHint(data, goldenHintData(), goldenHintDataSize, chunk)
				requireHintRule(t, err, c.rule)
			}
		})
	}
}

// TestHint_RejectsWrongDataFile (DD 2.4.6): the same hint checked against
// a file with another ID, another interval in its name, or another size is
// rejected.
func TestHint_RejectsWrongDataFile(t *testing.T) {
	t.Parallel()
	golden := readGolden(t, "hint_v2.hex")
	right := goldenHintData()
	cases := []struct {
		name string
		data FileName
		size int64
		rule hintRule
	}{
		{"other id", CompactFile(right.Interval(), 10), goldenHintDataSize, hintDataID},
		{"other lo", CompactFile(Interval{Lo: 2, Hi: 5}, 9), goldenHintDataSize, hintInterval},
		{"other hi", CompactFile(Interval{Lo: 3, Hi: 6}, 9), goldenHintDataSize, hintInterval},
		{"a segment with the same id", FileName{Kind: KindSegment, ID: 9}, goldenHintDataSize, hintInterval},
		{"smaller file", right, goldenHintDataSize - 1, hintDataSize},
		{"negative size", right, -1, hintDataSize},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			_, err := collectHint(golden, c.data, c.size, 0)
			requireHintRule(t, err, c.rule)
		})
	}
}

// failingReaderAt fails every read at or past failFrom.
type failingReaderAt struct {
	data     []byte
	failFrom int64
}

var errHintRead = errors.New("hint read failed")

func (r failingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off+int64(len(p)) > r.failFrom {
		return 0, errHintRead
	}
	return copy(p, r.data[off:]), nil
}

// TestHint_ReadErrorIsBadHint (ARCHITECTURE §3.2): a read error of the
// header, the trailer or an entry also rejects the hint, keeping the cause.
func TestHint_ReadErrorIsBadHint(t *testing.T) {
	t.Parallel()
	golden := readGolden(t, "hint_v2.hex")
	for _, failFrom := range []int64{0, goldenEntry1 + 1, goldenEntry2 + 1, goldenEntry3 + 1, int64(len(golden)) - 1} {
		r := failingReaderAt{data: golden, failFrom: failFrom}
		err := readHint(r, int64(len(golden)), goldenHintData(), goldenHintDataSize, 1,
			func(HintEntry) error { return nil })
		requireHintRule(t, err, hintReadFailed)
		require.ErrorIs(t, err, errHintRead)
	}
}

// shortReaderAt returns at most limit bytes per read and no error: a reader
// that breaks the io.ReaderAt contract.
type shortReaderAt struct {
	data  []byte
	limit int
}

func (r shortReaderAt) ReadAt(p []byte, off int64) (int, error) {
	return copy(p[:min(len(p), r.limit)], r.data[off:]), nil
}

// TestHint_ShortReadWithoutErrorIsBadHint (ARCHITECTURE §3.2, DD 3.5): a
// read that returns fewer bytes than asked and no error rejects the hint
// as a failed read, with io.ErrUnexpectedEOF as the cause; it is never
// taken as the end of the hint.
func TestHint_ShortReadWithoutErrorIsBadHint(t *testing.T) {
	t.Parallel()
	golden := readGolden(t, "hint_v2.hex")
	err := readHint(shortReaderAt{data: golden, limit: 5}, int64(len(golden)), goldenHintData(),
		goldenHintDataSize, 1, func(HintEntry) error { return nil })
	requireHintRule(t, err, hintReadFailed)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
}

// spotFailingReaderAt fails only the reads that cover byte failAt.
type spotFailingReaderAt struct {
	data   []byte
	failAt int64
}

func (r spotFailingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off <= r.failAt && r.failAt < off+int64(len(p)) {
		return 0, errHintRead
	}
	return copy(p, r.data[off:]), nil
}

// TestHint_EntryKeyReadErrorIsBadHint (ARCHITECTURE §3.2): with the smallest
// chunk an entry's fixed part and its key are read apart; a failed read of
// the key rejects the hint, keeping the cause.
func TestHint_EntryKeyReadErrorIsBadHint(t *testing.T) {
	t.Parallel()
	golden := readGolden(t, "hint_v2.hex")
	r := spotFailingReaderAt{data: golden, failAt: goldenEntry1 + HintEntryHeaderSize}
	err := readHint(r, int64(len(golden)), goldenHintData(), goldenHintDataSize, 1,
		func(HintEntry) error { return nil })
	requireHintRule(t, err, hintReadFailed)
	require.ErrorIs(t, err, errHintRead)
}

// TestHintWriter_RejectsInvalidEntries (DD 2.2.2): Add refuses an entry the
// format cannot hold or a reader would reject, and adds nothing for it.
// Keys over 4 GiB and 2^32 entries need too much memory to test.
func TestHintWriter_RejectsInvalidEntries(t *testing.T) {
	t.Parallel()
	for name, e := range map[string]HintEntry{
		"unknown type":         {Key: []byte("k"), Type: 3},
		"tombstone with value": {Key: []byte("k"), Type: TypeDelete, ValueSize: 1},
		"empty key":            {Type: TypePut, ValueSize: 1},
	} {
		w := &HintWriter{}
		require.ErrorIs(t, w.Add(e), ErrInvalidRecord, name)
		empty := (&HintWriter{}).Finish(goldenHintData(), 0)
		assert.Equal(t, empty, w.Finish(goldenHintData(), 0), "%s: nothing was added", name)
	}
	w := &HintWriter{}
	require.NoError(t, w.Add(HintEntry{Key: []byte("k"), Type: TypeDelete}), "a tombstone has no value")
}

// TestHint_CallbackErrorPassesThrough: fn's own error is not a bad hint.
func TestHint_CallbackErrorPassesThrough(t *testing.T) {
	t.Parallel()
	golden := readGolden(t, "hint_v2.hex")
	stop := errors.New("stop")
	err := readHint(bytes.NewReader(golden), int64(len(golden)), goldenHintData(), goldenHintDataSize, 0,
		func(HintEntry) error { return stop })
	require.ErrorIs(t, err, stop)
	assert.NotErrorIs(t, err, ErrBadHint)
}

// TestHint_WriterRejectsBadEntries: an entry without a key, with an
// unknown type, or a tombstone with a value is a caller bug.
func TestHint_WriterRejectsBadEntries(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		e    HintEntry
	}{
		{"empty key", HintEntry{Type: TypePut, ValueOffset: HeaderSize}},
		{"type 0", HintEntry{Key: []byte("k"), ValueOffset: HeaderSize + 1}},
		{"type 3", HintEntry{Key: []byte("k"), Type: 3, ValueOffset: HeaderSize + 1}},
		{"tombstone with a value", HintEntry{Key: []byte("k"), Type: TypeDelete, ValueSize: 1, ValueOffset: HeaderSize + 1}},
	} {
		var w HintWriter
		require.ErrorIs(t, w.Add(c.e), ErrInvalidRecord, c.name)
		assert.Zero(t, w.Len(), "%s: nothing was added", c.name)
	}
}
