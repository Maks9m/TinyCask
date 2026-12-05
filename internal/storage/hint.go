package storage

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math"
)

// Hint file layout (DD 2.2.2). Integers are little-endian, CRCs are IEEE:
//
//	header  24 B:   | "TCHINT01" | DataFileID 4B | DataFileSize 8B | CRC32 4B |
//	entry   28 B+K: | CRC32 4B | Timestamp 8B | KeySize 4B | ValSize 4B | ValueOffset 8B | Key |
//	trailer 16 B:   | "TCHEND01" | EntryCount 4B | CRC32 4B |
//
// The header and trailer CRCs cover the bytes before them in their part;
// an entry's CRC covers everything after it, key included. A compaction
// output holds only PUT records, so an entry has no type. The reader and
// its trust rules are in hint_read.go.
const (
	// HintHeaderSize is the hint header length.
	HintHeaderSize = 24
	// HintEntryHeaderSize is an entry's fixed part, before the key.
	HintEntryHeaderSize = 28
	// HintTrailerSize is the hint trailer length.
	HintTrailerSize = 16

	hintMagic    = "TCHINT01"
	hintEndMagic = "TCHEND01"
	hintMagicLen = 8
)

// Header, entry and trailer field offsets.
const (
	hdrDataID   = hintMagicLen
	hdrDataSize = hdrDataID + 4
	hdrCRC      = hdrDataSize + 8

	entCRC         = 0
	entTimestamp   = entCRC + 4
	entKeySize     = entTimestamp + 8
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

// HintEntry describes one record of a compaction output: what KeyDir needs
// to point at it without reading the data file.
type HintEntry struct {
	Key         []byte
	Timestamp   uint64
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

// Add appends e. It rejects an empty key or a key too long for its field,
// and a count that would overflow the trailer: both are caller bugs, since
// the entries come from valid records.
func (w *HintWriter) Add(e HintEntry) error {
	switch {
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
	binary.LittleEndian.PutUint32(ent[entKeySize:], uint32(len(e.Key)))
	binary.LittleEndian.PutUint32(ent[entValueSize:], e.ValueSize)
	binary.LittleEndian.PutUint64(ent[entValueOffset:], uint64(e.ValueOffset))
	binary.LittleEndian.PutUint32(ent[entCRC:], crc32.ChecksumIEEE(ent[entTimestamp:]))
	w.count++
	return nil
}

// Len returns the number of entries added.
func (w *HintWriter) Len() int { return int(w.count) }

// Finish returns the whole hint file for data file dataID of dataSize
// bytes: header, entries, trailer.
func (w *HintWriter) Finish(dataID uint32, dataSize int64) []byte {
	buf := make([]byte, 0, HintHeaderSize+len(w.entries)+HintTrailerSize)

	var hdr [HintHeaderSize]byte
	copy(hdr[:], hintMagic)
	binary.LittleEndian.PutUint32(hdr[hdrDataID:], dataID)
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
