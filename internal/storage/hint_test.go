package storage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Hint codec tests (DD 2.2.2, DD 2.4.6, ARCHITECTURE §3.2). Names contain
// "Hint" so the G6 verification command's filter selects them.

// goldenHintEntries are the entries pinned by testdata/hint_v1.hex: two
// records tiling a 53-byte compact_0000000007.data.
func goldenHintEntries() []HintEntry {
	return []HintEntry{
		{Key: []byte("k1"), Timestamp: 1, ValueSize: 5, ValueOffset: 23},
		{Key: []byte("key2"), Timestamp: 2, ValueSize: 0, ValueOffset: 53},
	}
}

const (
	goldenHintDataID   uint32 = 7
	goldenHintDataSize int64  = 53
)

// collectHint reads data as a hint and returns copies of its entries.
func collectHint(data []byte, dataID uint32, dataSize int64, chunk int) ([]HintEntry, error) {
	var got []HintEntry
	err := readHint(bytes.NewReader(data), int64(len(data)), dataID, dataSize, chunk, func(e HintEntry) error {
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

// TestHint_GoldenV1 pins the hint format (DD 2.2.2): HintWriter produces
// exactly the golden bytes, and ReadHint gives back the entries.
func TestHint_GoldenV1(t *testing.T) {
	t.Parallel()
	golden := readGolden(t, "hint_v1.hex")
	var w HintWriter
	for _, e := range goldenHintEntries() {
		require.NoError(t, w.Add(e))
	}
	assert.Equal(t, 2, w.Len())
	assert.Equal(t, golden, w.Finish(goldenHintDataID, goldenHintDataSize), "the hint format changed")

	got, err := collectHint(golden, goldenHintDataID, goldenHintDataSize, 0)
	require.NoError(t, err)
	assert.Equal(t, goldenHintEntries(), got)
}

// TestHint_RoundTripAnyChunk: random tiling entries read back the same
// whatever the chunk size, including chunks smaller than one entry.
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
		e := HintEntry{Key: key, Timestamp: rng.Uint64(), ValueSize: uint32(rng.IntN(100))}
		e.ValueOffset = ValueOffset(next, len(key))
		next += RecordSize(len(key), e.ValueSize)
		require.NoError(t, w.Add(e))
		want = append(want, e)
	}
	data := w.Finish(3, next)
	for _, chunk := range []int{1, HintEntryHeaderSize, 50, 4096, DefaultScanChunkSize} {
		got, err := collectHint(data, 3, next, chunk)
		require.NoError(t, err, "chunk %d", chunk)
		assert.Equal(t, want, got, "chunk %d", chunk)
	}
}

// TestHint_EmptyOutput: a merge with nothing live writes a 0-byte data
// file and a hint with no entries, which is trusted.
func TestHint_EmptyOutput(t *testing.T) {
	t.Parallel()
	var w HintWriter
	data := w.Finish(9, 0)
	assert.Len(t, data, HintHeaderSize+HintTrailerSize)
	got, err := collectHint(data, 9, 0, 0)
	require.NoError(t, err)
	assert.Empty(t, got)
}

// hintEdit changes golden hint bytes so that exactly one trust rule breaks.
type hintEdit func(b []byte) []byte

// Offsets in the golden hint.
const (
	goldenEntry1 = HintHeaderSize
	goldenEntry2 = goldenEntry1 + HintEntryHeaderSize + 2
	goldenTrl    = goldenEntry2 + HintEntryHeaderSize + 4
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
		{"header crc", flip(hdrCRC), hintHeaderCRC},
		{"header crc covers the data size", flip(hdrDataSize), hintHeaderCRC},
		{"data file id", func(b []byte) []byte {
			binary.LittleEndian.PutUint32(b[hdrDataID:], goldenHintDataID+1)
			resealHeader(b)
			return b
		}, hintDataID},
		{"data file size", func(b []byte) []byte {
			binary.LittleEndian.PutUint64(b[hdrDataSize:], uint64(goldenHintDataSize+1))
			resealHeader(b)
			return b
		}, hintDataSize},
		{"trailer magic", flip(goldenTrl), hintTrailerMagic},
		{"trailer crc", flip(goldenTrl + trlCRC), hintTrailerCRC},
		{"entry crc", flip(goldenEntry1 + entKey), hintEntryCRC},
		{"entry crc covers the value offset", flip(goldenEntry2 + entValueOffset), hintEntryCRC},
		{"empty key", setEntry32(goldenEntry1, entKeySize, 2, 0), hintEmptyKey},
		{"key longer than the file", setEntry32(goldenEntry1, entKeySize, 2, 0xFFFFFFFF), hintShortEntry},
		{"first record not at offset 0", setEntry64(goldenEntry1, entValueOffset, 2, 24), hintTiling},
		{"gap between records", setEntry64(goldenEntry2, entValueOffset, 4, 54), hintTiling},
		{"overlapping records", setEntry64(goldenEntry2, entValueOffset, 4, 52), hintTiling},
		{"negative value offset", setEntry64(goldenEntry1, entValueOffset, 2, 1<<63), hintTiling},
		{"record past the data file", setEntry32(goldenEntry2, entValueSize, 4, 1), hintTiling},
		{"records end before the data file", func(b []byte) []byte {
			// Drop entry 2 and fix the count: tiling alone is broken.
			out := append(append([]byte{}, b[:goldenEntry2]...), b[goldenTrl:]...)
			binary.LittleEndian.PutUint32(out[len(out)-HintTrailerSize+trlCount:], 1)
			resealTrailer(out)
			return out
		}, hintTiling},
		{"entry count", func(b []byte) []byte {
			binary.LittleEndian.PutUint32(b[goldenTrl+trlCount:], 3)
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
	golden := readGolden(t, "hint_v1.hex")
	for _, c := range trustRuleCases() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			data := c.edit(bytes.Clone(golden))
			for _, chunk := range []int{1, 40, 0} {
				_, err := collectHint(data, goldenHintDataID, goldenHintDataSize, chunk)
				requireHintRule(t, err, c.rule)
			}
		})
	}
}

// TestHint_RejectsWrongDataFile: the same hint checked against another
// file ID or a data file of another size is rejected.
func TestHint_RejectsWrongDataFile(t *testing.T) {
	t.Parallel()
	golden := readGolden(t, "hint_v1.hex")
	_, err := collectHint(golden, goldenHintDataID+1, goldenHintDataSize, 0)
	requireHintRule(t, err, hintDataID)
	_, err = collectHint(golden, goldenHintDataID, goldenHintDataSize-1, 0)
	requireHintRule(t, err, hintDataSize)
	_, err = collectHint(golden, goldenHintDataID, -1, 0)
	requireHintRule(t, err, hintDataSize)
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
	golden := readGolden(t, "hint_v1.hex")
	for _, failFrom := range []int64{0, goldenEntry1 + 1, goldenEntry2 + 1, int64(len(golden)) - 1} {
		r := failingReaderAt{data: golden, failFrom: failFrom}
		err := readHint(r, int64(len(golden)), goldenHintDataID, goldenHintDataSize, 1,
			func(HintEntry) error { return nil })
		requireHintRule(t, err, hintReadFailed)
		require.ErrorIs(t, err, errHintRead)
	}
}

// TestHint_CallbackErrorPassesThrough: fn's own error is not a bad hint.
func TestHint_CallbackErrorPassesThrough(t *testing.T) {
	t.Parallel()
	golden := readGolden(t, "hint_v1.hex")
	stop := errors.New("stop")
	err := readHint(bytes.NewReader(golden), int64(len(golden)), goldenHintDataID, goldenHintDataSize, 0,
		func(HintEntry) error { return stop })
	require.ErrorIs(t, err, stop)
	assert.NotErrorIs(t, err, ErrBadHint)
}

// TestHint_WriterRejectsEmptyKey: an entry without a key is a caller bug.
func TestHint_WriterRejectsEmptyKey(t *testing.T) {
	t.Parallel()
	var w HintWriter
	require.ErrorIs(t, w.Add(HintEntry{ValueOffset: HeaderSize}), ErrInvalidRecord)
	assert.Zero(t, w.Len(), "nothing was added")
}
