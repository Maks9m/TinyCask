package storage

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
)

// fuzzLog is the structured input of FuzzScanLog: up to maxFuzzRecords valid
// records cut from payload, then one kind of damage (DD 3.4, "Fuzz").
type fuzzLog struct {
	recs []Record
	offs []int64
	file []byte
	// intact is how many leading records the damage cannot touch: a scan
	// must yield at least these, unchanged.
	intact int
}

const (
	maxFuzzRecords = 16
	// Damage kinds, picked by kind % fuzzDamageKinds.
	fuzzNone, fuzzFlip, fuzzTruncate, fuzzLength, fuzzGarbage = 0, 1, 2, 3, 4
	fuzzDamageKinds                                           = 5
)

// buildFuzzLog turns fuzzer bytes into a log. Each record takes a key of
// 1..16 and a value of 0..63 bytes from payload; keys and values are
// whatever bytes come next, so the fuzzer controls the content.
func buildFuzzLog(t *testing.T, payload []byte, count, kind uint8, pos uint32, x byte) fuzzLog {
	var l fuzzLog
	rest := payload
	for range int(count) % (maxFuzzRecords + 1) {
		if len(rest) < 2 {
			break
		}
		keyLen, valueLen := 1+int(rest[0])%testMaxKeySize, int(rest[1])%testMaxValueSize
		rest = rest[2:]
		if len(rest) < keyLen+valueLen {
			break
		}
		rec := Record{Timestamp: uint64(len(l.recs)), Type: TypePut, Key: rest[:keyLen], Value: rest[keyLen : keyLen+valueLen]}
		if valueLen == 0 && keyLen%2 == 0 {
			rec.Type, rec.Value = TypeDelete, nil
		}
		rest = rest[keyLen+valueLen:]
		frame, err := Encode(rec)
		require.NoError(t, err)
		l.recs = append(l.recs, rec)
		l.offs = append(l.offs, int64(len(l.file)))
		l.file = append(l.file, frame...)
	}
	l.intact = len(l.recs)
	if len(l.file) == 0 {
		l.file = append(l.file, rest...) // nothing to damage: scan raw bytes
		l.intact = 0
		return l
	}

	// at returns the index of the record holding byte p.
	at := func(p int64) int {
		i := len(l.offs) - 1
		for l.offs[i] > p {
			i--
		}
		return i
	}
	p := int64(pos) % int64(len(l.file))
	switch int(kind) % fuzzDamageKinds {
	case fuzzFlip:
		l.file[p] ^= x | 1 // never a no-op
		l.intact = at(p)
	case fuzzTruncate:
		l.file = l.file[:p]
		l.intact = at(p)
	case fuzzLength:
		k := at(p)
		field := l.offs[k] + offKeySize
		if x%2 == 1 {
			field = l.offs[k] + offValueSize
		}
		binary.LittleEndian.PutUint32(l.file[field:], pos)
		l.intact = k
	case fuzzGarbage:
		l.file = append(l.file, rest...)
	}
	return l
}

// scanResult is what one scan yielded and where it ended.
type scanResult struct {
	recs   []Record
	offs   []int64
	offset int64
	err    error
}

func runScan(data []byte, chunk int) scanResult {
	sc := NewScanner(bytes.NewReader(data), int64(len(data)), ScanOptions{ChunkSize: chunk})
	var r scanResult
	for sc.Next() {
		rec := sc.Record()
		rec.Key, rec.Value = bytes.Clone(rec.Key), bytes.Clone(rec.Value)
		r.recs = append(r.recs, rec)
		r.offs = append(r.offs, sc.RecordOffset())
	}
	r.offset, r.err = sc.Offset(), sc.Err()
	return r
}

// FuzzScanLog feeds the scanner logs of valid records with one kind of damage
// (flipped byte, truncation, a lying length field, trailing garbage). The
// scanner sizes reads from header lengths, so it must never panic, never
// allocate from a length the file cannot hold (DD 2.2.1), yield every record
// before the damage unchanged, yield only records that re-encode to their
// bytes, and give the same result for any chunk size. ClassifyStop must not
// panic either (DD 2.4.4).
func FuzzScanLog(f *testing.F) {
	const maxAlloc = 1 << 20 // process-wide slack, as in FuzzDecodeRecord

	payload := []byte("\x03\x05keyvalue\x00\x10k\x07\x00\x04abcdefgh\x09\x3fxyz-tail-bytes-that-go-on-for-a-while....")
	for kind := range uint8(fuzzDamageKinds) {
		f.Add(payload, uint8(4), kind, uint32(30), byte(0x5a), uint16(0))
		f.Add(payload, uint8(4), kind, uint32(0xffffffff), byte(1), uint16(7))
	}
	f.Add([]byte{}, uint8(0), uint8(fuzzNone), uint32(0), byte(0), uint16(1))

	f.Fuzz(func(t *testing.T, payload []byte, count, kind uint8, pos uint32, x byte, chunk uint16) {
		l := buildFuzzLog(t, payload, count, kind, pos, x)

		var r scanResult
		allocated := heapBytes(func() { r = runScan(l.file, int(chunk)) })
		require.LessOrEqual(t, allocated, uint64(maxAlloc),
			"scan of %d bytes allocated %d bytes", len(l.file), allocated)

		require.GreaterOrEqual(t, len(r.recs), l.intact, "records before the damage are lost")
		for i := range l.intact {
			requireSameRecord(t, l.recs[i], r.recs[i], "record %d", i)
			require.Equal(t, l.offs[i], r.offs[i], "record %d", i)
		}
		for i, rec := range r.recs {
			frame, err := Encode(rec)
			require.NoError(t, err)
			require.Equal(t, frame, l.file[r.offs[i]:r.offs[i]+int64(len(frame))], "yielded record %d", i)
		}
		require.LessOrEqual(t, r.offset, int64(len(l.file)))

		again := runScan(l.file, 1+int(chunk)%61)
		require.Equal(t, r.offs, again.offs, "the chunk size changed the result")
		require.Equal(t, r.offset, again.offset, "the chunk size changed the stop")
		require.Equal(t, r.err == nil, again.err == nil, "the chunk size changed the outcome")

		if r.err != nil {
			var se *ScanError
			require.ErrorAs(t, r.err, &se)
			require.ErrorIs(t, r.err, ErrCorrupt, "a bytes.Reader never fails")
			_, err := ClassifyStop(bytes.NewReader(l.file), se.Offset, int64(len(l.file)))
			require.NoError(t, err)
		}
	})
}
