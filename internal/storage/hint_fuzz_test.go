package storage

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
)

// FuzzDecodeHint (DD 3.4, "Fuzz-тестування") checks that the hint reader
// never panics, never allocates from a claimed length, rejects only with
// ErrBadHint, and that a hint it trusts re-encodes to the same bytes.
//
// The data file's ID and size come from the input's own header, so the
// fuzzer reaches the entry checks instead of stopping at the header. The
// chunk is small to exercise the window refills.
func FuzzDecodeHint(f *testing.F) {
	const (
		maxAlloc = 1 << 20 // heap counters are process-wide: 1 MiB of slack
		chunk    = 37
	)
	golden := readGolden(f, "hint_v1.hex")
	f.Add(golden)
	f.Add(golden[:len(golden)-1])
	f.Add(golden[:HintHeaderSize+HintTrailerSize])
	var empty HintWriter
	f.Add(empty.Finish(1, 0))
	for _, c := range trustRuleCases() {
		f.Add(c.edit(bytes.Clone(golden)))
	}
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		dataID, dataSize := uint32(0), int64(0)
		if len(data) >= HintHeaderSize {
			dataID = binary.LittleEndian.Uint32(data[hdrDataID:])
			// Negative when the top bit is set: readHint must reject it.
			dataSize = int64(binary.LittleEndian.Uint64(data[hdrDataSize:]))
		}
		var (
			got []HintEntry
			err error
		)
		allocated := heapBytes(func() {
			err = readHint(bytes.NewReader(data), int64(len(data)), dataID, dataSize, chunk, func(e HintEntry) error {
				got = append(got, HintEntry{Key: bytes.Clone(e.Key), Timestamp: e.Timestamp, ValueSize: e.ValueSize, ValueOffset: e.ValueOffset})
				return nil
			})
		})
		require.LessOrEqual(t, allocated, uint64(maxAlloc)+uint64(16*len(data)),
			"readHint of %d bytes allocated %d bytes", len(data), allocated)
		if err != nil {
			require.ErrorIs(t, err, ErrBadHint)
			return
		}
		var w HintWriter
		for _, e := range got {
			require.NoError(t, w.Add(e), "a trusted entry must be writable")
		}
		require.Equal(t, data, w.Finish(dataID, dataSize), "a trusted hint must re-encode to the same bytes")
	})
}
