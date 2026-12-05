package storage

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// FuzzDecodeRecord checks that Decode never panics, never allocates from a
// claimed length (a lying length must not cause a huge allocation), and that
// accepted input re-encodes to the same bytes.
//
// heapBytes is process-wide, so the bound is 1 MiB of slack, not 0; trusting
// a 4 GiB length would still blow past it.
func FuzzDecodeRecord(f *testing.F) {
	const maxAlloc = 1 << 20

	for _, file := range []string{"record_v1_put.hex", "record_v1_delete.hex"} {
		f.Add(readGolden(f, file))
	}
	for _, rec := range []Record{
		{Type: TypePut, Key: []byte("k")},
		{Timestamp: 1, Type: TypePut, Key: []byte("key"), Value: []byte("value")},
		{Timestamp: 2, Type: TypeDelete, Key: []byte{0}},
	} {
		buf, err := Encode(rec)
		require.NoError(f, err)
		f.Add(buf)
		f.Add(buf[:len(buf)-1])
		f.Add(buf[:HeaderSize])
	}
	f.Add([]byte{})
	f.Add(rawFrame(1, 0xffffffff, 0xffffffff, nil, false))
	f.Add(rawFrame(2, 1, 1, []byte("kv"), true))

	f.Fuzz(func(t *testing.T, data []byte) {
		var (
			rec Record
			err error
		)
		allocated := heapBytes(func() { rec, err = Decode(data) })
		require.LessOrEqual(t, allocated, uint64(maxAlloc),
			"Decode of %d bytes allocated %d bytes", len(data), allocated)

		if err != nil {
			require.ErrorIs(t, err, ErrCorrupt)
			return
		}
		require.Equal(t, RecordSize(len(rec.Key), uint32(len(rec.Value))), int64(len(data)))

		again, err := Encode(rec)
		require.NoError(t, err, "a decoded record must be encodable")
		require.Equal(t, data, again, "decode(encode(x)) must reproduce the input exactly")
	})
}
