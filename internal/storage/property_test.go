package storage

import (
	"bytes"
	"encoding/binary"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// Property-based tests of DD 3.4 (properties 5 and 6) with rapid. A failing
// case is shrunk and saved under testdata/rapid/<TestName>/, and every saved
// case is replayed before new ones on the next run. Re-run one with
// -rapid.seed=<seed> or -rapid.failfile=<file>, as the failure message says.

// genValueSizes are the value sizes genValue draws as classes: empty, one
// byte, around the one-byte length boundary 255/256, a page and 64 KiB, so
// a log of a few records can outgrow one default read chunk
// (DefaultScanChunkSize).
func genValueSizes() []int { return []int{0, 1, 100, 255, 256, 4096, 65536} }

// genValue draws a value: a size class of genValueSizes or a random size up
// to testMaxValueSize, with bytes from a drawn seed, so a 64 KiB value
// costs one draw, not 65,536.
func genValue() *rapid.Generator[[]byte] {
	return rapid.Custom(func(t *rapid.T) []byte {
		sizes := genValueSizes()
		n := rapid.IntRange(0, testMaxValueSize).Draw(t, "value size")
		if class := rapid.IntRange(0, len(sizes)).Draw(t, "value size class"); class < len(sizes) {
			n = sizes[class]
		}
		seed := rapid.Uint64().Draw(t, "value seed")
		rng := rand.New(rand.NewPCG(seed, seed))
		v := make([]byte, n)
		for i := range v {
			v[i] = byte(rng.Uint32())
		}
		return v
	})
}

// genRecord draws a valid record: 1..testMaxKeySize key bytes and, for a PUT,
// a value of genValue. These bound the generator only; the format has no
// size limits (DD 2.2.1).
func genRecord() *rapid.Generator[Record] {
	return rapid.Custom(func(t *rapid.T) Record {
		rec := Record{
			Timestamp: rapid.Uint64().Draw(t, "timestamp"),
			Type:      TypeDelete,
			Key:       rapid.SliceOfN(rapid.Byte(), 1, testMaxKeySize).Draw(t, "key"),
		}
		if rapid.Bool().Draw(t, "put") {
			rec.Type = TypePut
			rec.Value = genValue().Draw(t, "value")
		}
		return rec
	})
}

// requireSameRecord compares two records field by field; a nil and an empty
// value are the same value.
func requireSameRecord(t require.TestingT, want, got Record, msgAndArgs ...any) {
	require.Equal(t, want.Timestamp, got.Timestamp, msgAndArgs...)
	require.Equal(t, want.Type, got.Type, msgAndArgs...)
	require.True(t, bytes.Equal(want.Key, got.Key), msgAndArgs...)
	require.True(t, bytes.Equal(want.Value, got.Value), msgAndArgs...)
}

// TestProperty_CodecRoundTripAndBitFlip is DD 3.4 property 5: for any record,
// Decode(Encode(r)) == r, and flipping any single bit of the encoding is
// rejected with ErrCorrupt (DD 2.2.1).
func TestProperty_CodecRoundTripAndBitFlip(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		rec := genRecord().Draw(t, "record")
		buf, err := Encode(rec)
		require.NoError(t, err)
		require.Equal(t, RecordSize(len(rec.Key), uint32(len(rec.Value))), int64(len(buf)))

		got, err := Decode(buf)
		require.NoError(t, err)
		requireSameRecord(t, rec, got)

		bit := rapid.IntRange(0, len(buf)*8-1).Draw(t, "bit")
		damaged := bytes.Clone(buf)
		damaged[bit/8] ^= 1 << (bit % 8)
		_, err = Decode(damaged)
		require.ErrorIs(t, err, ErrCorrupt, "bit %d flipped", bit)
	})
}

// Kinds of damage property 6 applies to a log, at most one per log.
const (
	damageNone     = "none"
	damageFlip     = "flipped byte"
	damageTruncate = "truncated"
	damageLength   = "wrong length field"
	damageGarbage  = "trailing garbage"
)

// damagedLog is a log with at most one damage and what a scan must report.
type damagedLog struct {
	recs  []Record // the log before damage
	offs  []int64  // record offsets before damage
	file  []byte   // the bytes after damage
	whole int      // records a scan must yield: recs[:whole]
	stop  int64    // where the scan must stop; -1: it reads to the end
	class StopClass
}

// drawDamagedLog draws a log of random records and applies one damage kind
// of property 6. The expected stop follows DD 2.4.4: Damaged when a whole
// valid record follows the bad bytes, TornTail otherwise.
func drawDamagedLog(t *rapid.T) damagedLog {
	d := damagedLog{recs: rapid.SliceOfN(genRecord(), 0, 12).Draw(t, "records"), stop: -1}
	for _, r := range d.recs {
		frame, err := Encode(r)
		require.NoError(t, err)
		d.offs = append(d.offs, int64(len(d.file)))
		d.file = append(d.file, frame...)
	}
	n := len(d.recs)
	d.whole = n
	end := func(k int) int64 { return d.offs[k] + RecordSize(len(d.recs[k].Key), uint32(len(d.recs[k].Value))) }
	// A record after the k-th survives the damage, so the stop is Damaged.
	classAfter := func(k int) StopClass {
		if k < n-1 {
			return Damaged
		}
		return TornTail
	}

	kinds := []string{damageNone, damageGarbage}
	if n > 0 {
		kinds = append(kinds, damageFlip, damageTruncate, damageLength)
	}
	switch rapid.SampledFrom(kinds).Draw(t, "damage") {
	case damageNone:
	case damageFlip:
		k := rapid.IntRange(0, n-1).Draw(t, "damaged record")
		pos := rapid.Int64Range(d.offs[k], end(k)-1).Draw(t, "flipped offset")
		d.file[pos] ^= rapid.ByteRange(1, 0xff).Draw(t, "xor")
		d.whole, d.stop, d.class = k, d.offs[k], classAfter(k)
	case damageTruncate:
		cut := rapid.Int64Range(0, int64(len(d.file))-1).Draw(t, "cut")
		d.file = d.file[:cut]
		d.whole = 0
		for d.whole < n && end(d.whole) <= cut {
			d.whole++
		}
		if d.whole < n && d.offs[d.whole] < cut {
			d.stop, d.class = d.offs[d.whole], TornTail
		}
	case damageLength:
		k := rapid.IntRange(0, n-1).Draw(t, "damaged record")
		field := d.offs[k] + offKeySize
		if rapid.Bool().Draw(t, "value size field") {
			field = d.offs[k] + offValueSize
		}
		old := binary.LittleEndian.Uint32(d.file[field:])
		next := rapid.Uint32().Filter(func(v uint32) bool { return v != old }).Draw(t, "length")
		binary.LittleEndian.PutUint32(d.file[field:], next)
		d.whole, d.stop, d.class = k, d.offs[k], classAfter(k)
	case damageGarbage:
		garbage := rapid.SliceOfN(rapid.Byte(), 1, 2*HeaderSize).Draw(t, "garbage")
		d.stop, d.class = int64(len(d.file)), TornTail
		d.file = append(d.file, garbage...)
	}
	return d
}

// The generators reach what they are meant to: in 1,000 draws, every value
// size class appears, and so do logs longer than one default read chunk
// (DD 3.4: a property is only as strong as its inputs).
func TestProperty_GeneratorReach(t *testing.T) {
	t.Parallel()
	const examples = 1000
	sizes := map[int]bool{}
	values := genValue()
	for i := range examples {
		sizes[len(values.Example(i))] = true
	}
	for _, n := range genValueSizes() {
		assert.True(t, sizes[n], "value size %d never drawn", n)
	}

	logs := rapid.Custom(drawDamagedLog)
	long, longest := 0, 0
	for i := range examples {
		n := len(logs.Example(i).file)
		longest = max(longest, n)
		if n > DefaultScanChunkSize {
			long++
		}
	}
	assert.Greater(t, long, examples/20,
		"logs longer than one %d-byte read chunk are common (longest %d)", DefaultScanChunkSize, longest)
}

// TestProperty_DamagedLogReading is DD 3.4 property 6: for a log with at most
// one damaged record (flipped byte, truncation, wrong length field) or
// trailing garbage, the scan yields exactly the records before the damage,
// stops where the damage starts, the stop is classified by the rule of
// DD 2.4.4, and none of it depends on the read chunk size.
func TestProperty_DamagedLogReading(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		d := drawDamagedLog(t)
		size := int64(len(d.file))
		chunks := []int{0, rapid.IntRange(1, 4*HeaderSize).Draw(t, "chunk")} // 0: the default

		for _, chunk := range chunks {
			sc := NewScanner(bytes.NewReader(d.file), size, ScanOptions{ChunkSize: chunk})
			var got int
			for sc.Next() {
				require.Less(t, got, d.whole, "chunk %d: a record past the damage", chunk)
				requireSameRecord(t, d.recs[got], sc.Record(), "chunk %d: record %d", chunk, got)
				require.Equal(t, d.offs[got], sc.RecordOffset(), "chunk %d: record %d", chunk, got)
				got++
			}
			require.Equal(t, d.whole, got, "chunk %d: records before the damage", chunk)

			if d.stop < 0 {
				require.NoError(t, sc.Err(), "chunk %d", chunk)
				assert.Equal(t, size, sc.Offset(), "chunk %d", chunk)
				continue
			}
			var se *ScanError
			require.ErrorAs(t, sc.Err(), &se, "chunk %d", chunk)
			require.ErrorIs(t, se, ErrCorrupt, "chunk %d", chunk)
			require.Equal(t, d.stop, se.Offset, "chunk %d", chunk)

			class, err := classifyStop(bytes.NewReader(d.file), se.Offset, size, max(chunk, 1))
			require.NoError(t, err)
			require.Equal(t, d.class, class, "chunk %d: DD 2.4.4 verdict", chunk)
		}
		if d.stop >= 0 {
			class, err := ClassifyStop(bytes.NewReader(d.file), d.stop, size)
			require.NoError(t, err)
			require.Equal(t, d.class, class, "default chunk: DD 2.4.4 verdict")
		}
	})
}
