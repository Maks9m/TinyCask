package storage

import (
	"encoding/binary"
	"hash/crc32"
	"math"
	"strconv"
)

// Record format v1 (DD 2.2.1), frozen:
//
//	| CRC32 4B | Timestamp 8B | Type 1B | KeySize 4B | ValSize 4B | Key | Value |
//
// Integers are little-endian. The CRC (IEEE) covers every byte after itself.
// The format has no size limits: those are write policy, checked only by the
// engine's Put (DD 2.8.2), so a reader never rejects an old record for its
// size.
const (
	// HeaderSize is the fixed header length in bytes.
	HeaderSize = 21

	// MinKeySize is the shortest valid key; empty keys are invalid.
	MinKeySize = 1
)

// Header field offsets.
const (
	offCRC       = 0
	offTimestamp = offCRC + 4
	offType      = offTimestamp + 8
	offKeySize   = offType + 1
	offValueSize = offKeySize + 4
	offPayload   = offValueSize + 4
)

// Compile-time check: the offsets must add up to HeaderSize.
var _ = [1]struct{}{}[offPayload-HeaderSize]

// RecordType is the one-byte record kind in the header.
type RecordType uint8

const (
	// TypePut stores a value for a key.
	TypePut RecordType = 1
	// TypeDelete is a tombstone; its value size must be zero.
	TypeDelete RecordType = 2
)

// Valid reports whether t is a known v1 type.
func (t RecordType) Valid() bool { return t == TypePut || t == TypeDelete }

// checkStructure applies the format rules a header alone can break (DD 2.2.1
// rules 1–3), shared by Encode and Decode. Empty violation means OK.
func checkStructure(t RecordType, keySize, valueSize uint64) (violation, string) {
	u := func(n uint64) string { return strconv.FormatUint(n, 10) }
	switch {
	case !t.Valid():
		return violUnknownType, "type " + u(uint64(t))
	case keySize < MinKeySize:
		return violEmptyKey, "key size 0"
	case t == TypeDelete && valueSize != 0:
		return violTombstoneValue, "value size " + u(valueSize)
	}
	return "", ""
}

// Record is one decoded log entry.
type Record struct {
	Timestamp uint64 // Unix ns; informational, ordering is (FileID, offset)
	Type      RecordType
	Key       []byte
	Value     []byte // empty for tombstones
}

// header is a decoded record header that passed the structure rules. Its
// lengths are not yet checked against any file.
type header struct {
	CRC       uint32
	Timestamp uint64
	Type      RecordType
	KeySize   uint32
	ValueSize uint32
}

// RecordSize is the full frame length this header describes.
func (h header) RecordSize() int64 {
	return frameSize(int64(h.KeySize), int64(h.ValueSize))
}

// RecordSize returns HeaderSize + keyLen + valueSize.
func RecordSize(keyLen int, valueSize uint32) int64 {
	return frameSize(int64(keyLen), int64(valueSize))
}

// RecordOffset returns valueOffset - HeaderSize - keyLen: where the record
// starts, from the value offset the KeyDir stores.
func RecordOffset(valueOffset int64, keyLen int) int64 {
	return valueOffset - HeaderSize - int64(keyLen)
}

// ValueOffset is the inverse of RecordOffset.
func ValueOffset(recordOffset int64, keyLen int) int64 {
	return recordOffset + HeaderSize + int64(keyLen)
}

func frameSize(keyLen, valueSize int64) int64 {
	return HeaderSize + keyLen + valueSize
}

// Encode checks r against the format rules only (DD 2.2.1) and returns its
// whole frame in one buffer, so it can be written with one Write. Violations
// return ErrInvalidRecord. Size limits are the caller's policy.
func Encode(r Record) ([]byte, error) {
	keySize, valueSize := uint64(len(r.Key)), uint64(len(r.Value))
	if rule, detail := checkStructure(r.Type, keySize, valueSize); rule != "" {
		return nil, invalid(rule, "%s", detail)
	}
	if keySize > math.MaxUint32 || valueSize > math.MaxUint32 {
		return nil, invalid(violFieldOverflow, "key size %d, value size %d", keySize, valueSize)
	}

	// The uint32 casts are safe: both sizes were just bounded.
	buf := make([]byte, RecordSize(len(r.Key), uint32(valueSize)))
	binary.LittleEndian.PutUint64(buf[offTimestamp:], r.Timestamp)
	buf[offType] = byte(r.Type)
	binary.LittleEndian.PutUint32(buf[offKeySize:], uint32(keySize))
	binary.LittleEndian.PutUint32(buf[offValueSize:], uint32(valueSize))
	n := copy(buf[offPayload:], r.Key)
	copy(buf[offPayload+n:], r.Value)
	binary.LittleEndian.PutUint32(buf[offCRC:], crc32.ChecksumIEEE(buf[offTimestamp:]))
	return buf, nil
}

// decodeHeader checks the first HeaderSize bytes against the structure rules
// (length, type, empty key, tombstone value) and never reads past them. The
// caller must check the lengths against the bytes in the file before sizing
// a read from them (DD 2.2.1). Failures wrap ErrCorrupt.
func decodeHeader(buf []byte) (header, error) {
	if len(buf) < HeaderSize {
		return header{}, corrupt(violShortHeader, "have %d of %d bytes", len(buf), HeaderSize)
	}
	h := header{
		CRC:       binary.LittleEndian.Uint32(buf[offCRC:]),
		Timestamp: binary.LittleEndian.Uint64(buf[offTimestamp:]),
		Type:      RecordType(buf[offType]),
		KeySize:   binary.LittleEndian.Uint32(buf[offKeySize:]),
		ValueSize: binary.LittleEndian.Uint32(buf[offValueSize:]),
	}
	if rule, detail := checkStructure(h.Type, uint64(h.KeySize), uint64(h.ValueSize)); rule != "" {
		return header{}, corrupt(rule, "%s", detail)
	}
	return h, nil
}

// Decode validates buf as exactly one record (header → type → empty key →
// tombstone value → payload length → CRC). Failures wrap ErrCorrupt.
//
// No allocation: Key and Value alias buf, capped so appending to one can't
// overwrite the other. Copy them before reusing buf.
func Decode(buf []byte) (Record, error) {
	h, err := decodeHeader(buf)
	if err != nil {
		return Record{}, err
	}
	size := h.RecordSize()
	switch have := int64(len(buf)); {
	case have < size:
		return Record{}, corrupt(violShortPayload, "have %d of %d bytes", have, size)
	case have > size:
		return Record{}, corrupt(violTrailingBytes, "have %d bytes, record is %d", have, size)
	}
	if sum := crc32.ChecksumIEEE(buf[offTimestamp:]); sum != h.CRC {
		return Record{}, corrupt(violChecksum, "stored 0x%08x, computed 0x%08x", h.CRC, sum)
	}
	keyEnd := offPayload + int(h.KeySize)
	return Record{
		Timestamp: h.Timestamp,
		Type:      h.Type,
		Key:       buf[offPayload:keyEnd:keyEnd],
		Value:     buf[keyEnd:len(buf):len(buf)],
	}, nil
}
