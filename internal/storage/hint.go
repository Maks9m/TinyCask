package storage

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math"
)

// Hint file layout, v2 (DD 2.2.2). Integers are little-endian, CRCs are IEEE:
//
//	header  32 B:   | "TCHINT02" | DataFileID 4B | IntervalLo 4B | IntervalHi 4B | DataFileSize 8B | CRC32 4B |
//	entry   29 B+K: | CRC32 4B | Timestamp 8B | Type 1B | KeySize 4B | ValSize 4B | ValueOffset 8B | Key |
//	trailer 16 B:   | "TCHEND01" | EntryCount 4B | CRC32 4B |
//
// The header and trailer CRCs cover the bytes before them in their part;
// an entry's CRC covers everything after it, key included. An output may
// hold tombstones (DD 2.5.2), so an entry carries the record's Type; a
// tombstone's ValSize is 0 and its ValueOffset is where its empty value
// would start. The reader and its trust rules are in hint_read.go.
const (
	// HintHeaderSize is the hint header length.
	HintHeaderSize = 32
	// HintEntryHeaderSize is an entry's fixed part, before the key.
	HintEntryHeaderSize = 29
	// HintTrailerSize is the hint trailer length.
	HintTrailerSize = 16

	hintMagic = "TCHINT02"
	// hintMagicV1 is the retired v1 magic (DD 2.2.2). A hint carrying it is
	// rejected under its own rule, so the log says why.
	hintMagicV1  = "TCHINT01"
	hintEndMagic = "TCHEND01"
	hintMagicLen = 8
)

// Header, entry and trailer field offsets.
const (
	hdrDataID   = hintMagicLen
	hdrLo       = hdrDataID + 4
	hdrHi       = hdrLo + 4
	hdrDataSize = hdrHi + 4
	hdrCRC      = hdrDataSize + 8

	entCRC         = 0
	entTimestamp   = entCRC + 4
	entType        = entTimestamp + 8
	entKeySize     = entType + 1
	entValueSize   = entKeySize + 4
	entValueOffset = entValueSize + 4
	entKey         = entValueOffset + 8

	trlCount = hintMagicLen
	trlCRC   = trlCount + 4
)

// Compile-time checks: the offsets must add up to the part sizes.
var (
	_ = [1]struct{}{}[hdrCRC+4-HintHeaderSize]
	_ = [1]struct{}{}[entKey-HintEntryHeaderSize]
	_ = [1]struct{}{}[trlCRC+4-HintTrailerSize]
)

// HintEntry describes one record of a compaction output: what recovery
// needs to apply it to KeyDir and the file counters without reading the
// data file.
type HintEntry struct {
	Key         []byte
	Timestamp   uint64
	Type        RecordType
	ValueSize   uint32
	ValueOffset int64
}

// HintWriter collects the entries of one compaction output in the order the
// records were written, then Finish adds the header and trailer
// (ARCHITECTURE §3.2). The header needs the final data size, so nothing is
// written to disk before the output is committed. Not safe for concurrent
// use.
type HintWriter struct {
	entries []byte
	count   uint32
}

// Add appends e. It rejects an unknown type, a tombstone with a value, an
// empty key or a key too long for its field, and a count that would
// overflow the trailer: all are caller bugs, since the entries come from
// valid records.
func (w *HintWriter) Add(e HintEntry) error {
	switch {
	case !e.Type.Valid():
		return fmt.Errorf("%w: hint entry of type %d", ErrInvalidRecord, e.Type)
	case e.Type == TypeDelete && e.ValueSize != 0:
		return fmt.Errorf("%w: hint tombstone with a %d-byte value", ErrInvalidRecord, e.ValueSize)
	case len(e.Key) < MinKeySize:
		return fmt.Errorf("%w: hint entry with an empty key", ErrInvalidRecord)
	case uint64(len(e.Key)) > math.MaxUint32:
		return fmt.Errorf("%w: hint key of %d bytes", ErrInvalidRecord, len(e.Key))
	case w.count == math.MaxUint32:
		return fmt.Errorf("%w: hint holds %d entries already", ErrInvalidRecord, w.count)
	}
	start := len(w.entries)
	w.entries = append(w.entries, make([]byte, HintEntryHeaderSize)...)
	w.entries = append(w.entries, e.Key...)
	ent := w.entries[start:]
	binary.LittleEndian.PutUint64(ent[entTimestamp:], e.Timestamp)
	ent[entType] = byte(e.Type)
	binary.LittleEndian.PutUint32(ent[entKeySize:], uint32(len(e.Key)))
	binary.LittleEndian.PutUint32(ent[entValueSize:], e.ValueSize)
	binary.LittleEndian.PutUint64(ent[entValueOffset:], uint64(e.ValueOffset))
	binary.LittleEndian.PutUint32(ent[entCRC:], crc32.ChecksumIEEE(ent[entTimestamp:]))
	w.count++
	return nil
}

// Len returns the number of entries added.
func (w *HintWriter) Len() int { return int(w.count) }

// Finish returns the whole hint file for data file data of dataSize bytes:
// header (with data's ID and interval), entries, trailer.
func (w *HintWriter) Finish(data FileName, dataSize int64) []byte {
	buf := make([]byte, 0, HintHeaderSize+len(w.entries)+HintTrailerSize)

	var hdr [HintHeaderSize]byte
	copy(hdr[:], hintMagic)
	iv := data.Interval()
	binary.LittleEndian.PutUint32(hdr[hdrDataID:], data.ID)
	binary.LittleEndian.PutUint32(hdr[hdrLo:], iv.Lo)
	binary.LittleEndian.PutUint32(hdr[hdrHi:], iv.Hi)
	binary.LittleEndian.PutUint64(hdr[hdrDataSize:], uint64(dataSize))
	binary.LittleEndian.PutUint32(hdr[hdrCRC:], crc32.ChecksumIEEE(hdr[:hdrCRC]))
	buf = append(buf, hdr[:]...)

	buf = append(buf, w.entries...)

	var trl [HintTrailerSize]byte
	copy(trl[:], hintEndMagic)
	binary.LittleEndian.PutUint32(trl[trlCount:], w.count)
	binary.LittleEndian.PutUint32(trl[trlCRC:], crc32.ChecksumIEEE(trl[:trlCRC]))
	return append(buf, trl[:]...)
}
