package storage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// classifyChunks are the chunk sizes every case runs with: the verdict must
// not depend on them (DD 3.4 property 6). Chunk 1 forces the streamed CRC.
var classifyChunks = []int{1, 7, HeaderSize, 64, DefaultScanChunkSize}

// fourRecords is a, b, c, d back to back. c's value holds a whole valid frame
// followed by two padding bytes.
func fourRecords(tb testing.TB) ([]byte, []int64) {
	tb.Helper()
	inner, err := Encode(Record{Timestamp: 9, Type: TypePut, Key: []byte("inner"), Value: []byte("x")})
	require.NoError(tb, err)
	return encodeAll(tb,
		Record{Timestamp: 1, Type: TypePut, Key: []byte("a"), Value: []byte("alpha")},
		Record{Timestamp: 2, Type: TypeDelete, Key: []byte("b")},
		Record{Timestamp: 3, Type: TypePut, Key: []byte("c"), Value: append(append([]byte("value of c: "), inner...), "!!"...)},
		Record{Timestamp: 4, Type: TypePut, Key: []byte("d"), Value: []byte("delta")},
	)
}

// TestClassifyStop_SearchRule pins the exact verdict of DD 2.4.4 for each
// kind of early stop. The stop offset comes from a real scan, so the
// scanner and the classifier are checked together.
func TestClassifyStop_SearchRule(t *testing.T) {
	t.Parallel()
	file, offs := fourRecords(t)
	cOff, dOff := offs[2], offs[3]
	abc := file[:dOff]
	garbage := make([]byte, 4096)
	rng := rand.New(rand.NewPCG(1, 2)) // fixed seed: the garbage is the same every run
	for i := range garbage {
		garbage[i] = byte(rng.Uint32())
	}
	edit := func(f func(b []byte)) []byte {
		b := bytes.Clone(file)
		f(b)
		return b
	}

	tests := []struct {
		name string
		data []byte
		stop int64
		want StopClass
	}{
		{"cut inside the header", file[:dOff+HeaderSize-3], dOff, TornTail},
		{"cut inside the value", file[:len(file)-1], dOff, TornTail},
		{"zero-filled tail", append(bytes.Clone(abc), make([]byte, 4096)...), dOff, TornTail},
		{"garbage tail", append(bytes.Clone(abc), garbage...), dOff, TornTail},
		{"flipped byte in the last record", edit(func(b []byte) { b[len(b)-1] ^= 0xff }), dOff, TornTail},
		{"flipped value byte followed by an intact record",
			edit(func(b []byte) { b[dOff-1] ^= 0xff }), cOff, Damaged},
		{"flipped length field followed by an intact record",
			edit(func(b []byte) { binary.LittleEndian.PutUint32(b[cOff+offValueSize:], 1<<30) }), cOff, Damaged},
		{"flipped type followed by an intact record",
			edit(func(b []byte) { b[offs[1]+offType] = 7 }), offs[1], Damaged},
		// The rule's documented false alarm: a torn record whose value holds a
		// whole valid frame fails Open instead of losing data.
		{"torn record whose value holds a valid frame", file[:dOff-1], cOff, Damaged},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, sc, err := scanBytes(t, tc.data, ScanOptions{})
			require.ErrorIs(t, err, ErrCorrupt, "the case must make the scan stop early")
			require.Equal(t, tc.stop, sc.Offset(), "scan stop offset")

			for _, chunk := range classifyChunks {
				got, err := classifyStop(bytes.NewReader(tc.data), tc.stop, int64(len(tc.data)), chunk)
				require.NoError(t, err)
				assert.Equal(t, tc.want, got, "chunk %d", chunk)
			}
		})
	}
}

// TestClassifyStop_FindsRecordAtWindowEdge (DD 2.4.4): the only valid record
// after the stop starts at the last offset of the first window and is longer
// than the window, so the verdict needs both the window's last position and
// the streamed CRC. Bytes after the record must not enter its CRC.
func TestClassifyStop_FindsRecordAtWindowEdge(t *testing.T) {
	t.Parallel()
	for _, chunk := range []int{HeaderSize, 64, 100} {
		// A window starts at stop+1 and its last header offset is chunk
		// bytes later (chunk >= HeaderSize), so the record goes at chunk+1.
		frame, err := Encode(Record{Timestamp: 1, Type: TypePut, Key: []byte("k"), Value: bytes.Repeat([]byte("v"), 3*chunk)})
		require.NoError(t, err)
		file := append(make([]byte, chunk+1), frame...) // zeros hold no valid record
		file = append(file, make([]byte, 2*chunk)...)   // trailing bytes past the record

		got, err := classifyStop(bytes.NewReader(file), 0, int64(len(file)), chunk)
		require.NoError(t, err)
		assert.Equal(t, Damaged, got, "chunk %d", chunk)
	}
}

// TestClassifyStop_HeaderClaimingBytesPastEOFIsTorn (DD 2.2.1, DD 2.4.4): a
// header that passes the structure rules but claims more bytes than the file
// has is not a valid record, so it cannot make a stop Damaged.
func TestClassifyStop_HeaderClaimingBytesPastEOFIsTorn(t *testing.T) {
	t.Parallel()
	// The header sits 100 bytes in and claims 10 value bytes more than the 3
	// that follow: past the end of the file, but by less than its offset, so
	// the check must compare against the bytes left after it, not the size.
	const (
		prefix       = 100
		claimedValue = 3 + 10
	)
	file := append(make([]byte, prefix), rawFrame(byte(TypePut), 1, claimedValue, []byte("kabc"), true)...)
	for _, chunk := range classifyChunks {
		got, err := classifyStop(bytes.NewReader(file), 0, int64(len(file)), chunk)
		require.NoError(t, err)
		assert.Equal(t, TornTail, got, "chunk %d", chunk)
	}
}

func TestClassifyStop_NothingAfterTheStopIsTorn(t *testing.T) {
	t.Parallel()
	file, _ := fourRecords(t)
	size := int64(len(file))
	for _, stop := range []int64{size, size - 1, size - HeaderSize} {
		got, err := ClassifyStop(bytes.NewReader(file), stop, size)
		require.NoError(t, err)
		assert.Equal(t, TornTail, got, "stop %d", stop)
	}
}

// TestClassifyStop_ReadsInBoundedChunks: a valid 1 MiB record after the stop
// is found without any read longer than the window.
func TestClassifyStop_ReadsInBoundedChunks(t *testing.T) {
	t.Parallel()
	big, err := Encode(Record{Type: TypePut, Key: []byte("big"), Value: bytes.Repeat([]byte("v"), 1<<20)})
	require.NoError(t, err)
	data := append([]byte("junk"), big...)
	const chunk = 64
	cr := &countingReader{r: bytes.NewReader(data)}

	got, err := classifyStop(cr, 0, int64(len(data)), chunk)
	require.NoError(t, err)
	assert.Equal(t, Damaged, got)
	assert.LessOrEqual(t, cr.maxRead, chunk+HeaderSize)
}

func TestClassifyStop_Errors(t *testing.T) {
	t.Parallel()
	file, offs := fourRecords(t)
	size := int64(len(file))

	_, err := ClassifyStop(bytes.NewReader(file), -1, size)
	require.Error(t, err)
	_, err = ClassifyStop(bytes.NewReader(file), size+1, size)
	require.Error(t, err)

	// A reader that fails is an I/O error, never a verdict.
	errDisk := errors.New("disk on fire")
	_, err = ClassifyStop(failingReader{err: errDisk}, offs[1], size)
	require.ErrorIs(t, err, errDisk)

	// A file shorter than the size it was scanned with is a reader fault too.
	_, err = ClassifyStop(bytes.NewReader(file[:offs[2]]), offs[1], size)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
}

// TestClassifyStop_StreamedReadErrorIsAnError: a read that fails while the
// CRC of a record longer than the window is streamed is an I/O error, not a
// verdict, though a valid header was already seen.
func TestClassifyStop_StreamedReadErrorIsAnError(t *testing.T) {
	t.Parallel()
	big, err := Encode(Record{Type: TypePut, Key: []byte("big"), Value: bytes.Repeat([]byte("v"), 4096)})
	require.NoError(t, err)
	data := append([]byte("junk"), big...)
	const chunk = 64
	// The first window (chunk+HeaderSize bytes from offset 1) reads fine;
	// the streamed CRC reads past it and fails.
	r := failingReaderAt{data: data, failFrom: 1 + chunk + 2*HeaderSize}
	_, err = classifyStop(r, 0, int64(len(data)), chunk)
	require.ErrorIs(t, err, errHintRead)
}

func TestStopClass_String(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "torn tail", TornTail.String())
	assert.Equal(t, "damaged", Damaged.String())
	assert.Equal(t, "StopClass(0)", StopClass(0).String())
}

// failingReader fails every read.
type failingReader struct{ err error }

func (f failingReader) ReadAt([]byte, int64) (int, error) { return 0, f.err }
