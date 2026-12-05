package storage

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"

	"github.com/Maks9m/TinyCask/internal/vfs"
)

// Reading and trusting a hint file (DD 2.4.6, ARCHITECTURE §3.2). The
// layout and the writer are in hint.go.

// hintRule names the trust rule of DD 2.4.6 a hint breaks. Tests pick
// cases by these names.
type hintRule string

const (
	hintShortFile    hintRule = "file shorter than header and trailer"
	hintHeaderMagic  hintRule = "bad header magic"
	hintOldVersion   hintRule = "retired hint format v1"
	hintHeaderCRC    hintRule = "header checksum mismatch"
	hintDataID       hintRule = "data file ID mismatch"
	hintInterval     hintRule = "interval differs from the data file name"
	hintDataSize     hintRule = "data file size mismatch"
	hintTrailerMagic hintRule = "bad trailer magic"
	hintTrailerCRC   hintRule = "trailer checksum mismatch"
	hintShortEntry   hintRule = "entry cut by the trailer"
	hintEmptyKey     hintRule = "entry with an empty key"
	hintEntryType    hintRule = "entry with an unknown type"
	hintTombValue    hintRule = "tombstone entry with a value"
	hintEntryCRC     hintRule = "entry checksum mismatch"
	hintTiling       hintRule = "entries do not tile the data file"
	hintEntryCount   hintRule = "entry count mismatch"
	hintReadFailed   hintRule = "read failed"
)

// hintError is behind ErrBadHint and keeps the rule for tests.
type hintError struct {
	rule   hintRule
	detail string
	cause  error // a read error, or nil
}

func (e *hintError) Error() string {
	msg := fmt.Sprintf("%v: %s (%s)", ErrBadHint, e.rule, e.detail)
	if e.cause != nil {
		msg += ": " + e.cause.Error()
	}
	return msg
}

func (e *hintError) Unwrap() []error {
	if e.cause == nil {
		return []error{ErrBadHint}
	}
	return []error{ErrBadHint, e.cause}
}

func badHint(rule hintRule, format string, args ...any) error {
	return &hintError{rule: rule, detail: fmt.Sprintf(format, args...)}
}

// ReadHint checks hint file f against data file data of dataSize bytes and
// calls fn for every entry in file order (ARCHITECTURE §3.2). It reads in
// bounded chunks and never sizes a buffer from a length it has not checked
// against the bytes left in the hint (DD 2.2.1, ARCHITECTURE §9).
//
// Every trust rule of DD 2.4.6 is applied: magic and CRC of header and
// trailer, DataFileID, interval and DataFileSize against data, each entry's
// CRC, non-empty key, Type 1 or 2 and a zero ValSize for a tombstone,
// entries tiling the data file from 0 to dataSize, and EntryCount. Any
// failure, a read error included, wraps ErrBadHint. An error from fn is
// returned unchanged.
//
// The entry count and the end of the tiling are known only at the end, so
// fn may have seen entries of a hint that is then rejected: the caller
// keeps them aside until ReadHint returns nil. HintEntry.Key aliases an
// internal buffer and is valid only during the call.
func ReadHint(f vfs.File, data FileName, dataSize int64, fn func(HintEntry) error) error {
	size, err := f.Size()
	if err != nil {
		return &hintError{rule: hintReadFailed, detail: "size", cause: err}
	}
	return readHint(f, size, data, dataSize, DefaultScanChunkSize, fn)
}

// readHint is ReadHint over any ReaderAt of size bytes, so fuzzing and unit
// tests can use small chunks without a file.
func readHint(r io.ReaderAt, size int64, data FileName, dataSize int64, chunk int,
	fn func(HintEntry) error,
) error {
	if size < HintHeaderSize+HintTrailerSize {
		return badHint(hintShortFile, "%d bytes", size)
	}
	count, err := checkHintEnds(r, size, data, dataSize)
	if err != nil {
		return err
	}
	cr := hintChunks{r: r, end: size - HintTrailerSize, chunk: max(chunk, HintEntryHeaderSize)}
	var (
		seen int64
		next int64 // where the next record must start in the data file
	)
	for off := int64(HintHeaderSize); off < cr.end; seen++ {
		e, n, err := cr.entry(off)
		if err != nil {
			return err
		}
		if next, err = tile(e, next, dataSize); err != nil {
			return err
		}
		if err := fn(e); err != nil {
			return err
		}
		off += n
	}
	if seen != int64(count) {
		return badHint(hintEntryCount, "trailer says %d, file holds %d", count, seen)
	}
	if next != dataSize {
		return badHint(hintTiling, "entries end at %d, data file is %d bytes", next, dataSize)
	}
	return nil
}

// checkHintEnds verifies the header against the data file and the trailer,
// and returns the trailer's entry count.
func checkHintEnds(r io.ReaderAt, size int64, data FileName, dataSize int64) (uint32, error) {
	var hdr [HintHeaderSize]byte
	if err := readExact(r, hdr[:], 0); err != nil {
		return 0, err
	}
	switch magic := string(hdr[:hintMagicLen]); {
	case magic == hintMagicV1:
		return 0, badHint(hintOldVersion, "%q is no longer trusted (DD 2.2.2)", magic)
	case magic != hintMagic:
		return 0, badHint(hintHeaderMagic, "%q", magic)
	case crc32.ChecksumIEEE(hdr[:hdrCRC]) != binary.LittleEndian.Uint32(hdr[hdrCRC:]):
		return 0, badHint(hintHeaderCRC, "header")
	}
	if id := binary.LittleEndian.Uint32(hdr[hdrDataID:]); id != data.ID {
		return 0, badHint(hintDataID, "hint is for file %d, not %d", id, data.ID)
	}
	got := Interval{Lo: binary.LittleEndian.Uint32(hdr[hdrLo:]), Hi: binary.LittleEndian.Uint32(hdr[hdrHi:])}
	if want := data.Interval(); got != want {
		return 0, badHint(hintInterval, "hint says %v, %s says %v", got, data, want)
	}
	if ds := binary.LittleEndian.Uint64(hdr[hdrDataSize:]); dataSize < 0 || ds != uint64(dataSize) {
		return 0, badHint(hintDataSize, "hint says %d bytes, data file is %d", ds, dataSize)
	}

	var trl [HintTrailerSize]byte
	if err := readExact(r, trl[:], size-HintTrailerSize); err != nil {
		return 0, err
	}
	switch {
	case string(trl[:hintMagicLen]) != hintEndMagic:
		return 0, badHint(hintTrailerMagic, "%q", trl[:hintMagicLen])
	case crc32.ChecksumIEEE(trl[:trlCRC]) != binary.LittleEndian.Uint32(trl[trlCRC:]):
		return 0, badHint(hintTrailerCRC, "trailer")
	}
	return binary.LittleEndian.Uint32(trl[trlCount:]), nil
}

// tile checks that e's record starts exactly at next and fits in the data
// file, and returns where the following record must start.
func tile(e HintEntry, next, dataSize int64) (int64, error) {
	// A negative offset would overflow RecordOffset; it can never tile.
	if e.ValueOffset < 0 || RecordOffset(e.ValueOffset, len(e.Key)) != next {
		return 0, badHint(hintTiling, "record of value offset %d does not start at %d", e.ValueOffset, next)
	}
	size := RecordSize(len(e.Key), e.ValueSize)
	if size > dataSize-next {
		return 0, badHint(hintTiling, "record at %d of %d bytes ends past %d", next, size, dataSize)
	}
	return next + size, nil
}

// readExact fills p from off; anything short is a read failure.
func readExact(r io.ReaderAt, p []byte, off int64) error {
	n, err := r.ReadAt(p, off)
	if n == len(p) {
		return nil
	}
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	return &hintError{rule: hintReadFailed, detail: fmt.Sprintf("%d of %d bytes at %d", n, len(p), off), cause: err}
}

// hintChunks reads the entry region [HintHeaderSize, end) in chunks.
type hintChunks struct {
	r     io.ReaderAt
	end   int64
	chunk int
	// buf is reused; it grows to max(chunk, largest entry), never past end.
	buf []byte
	// win holds bytes [winOff, winOff+len(win)); it aliases buf.
	win    []byte
	winOff int64
}

// entry decodes and checks the entry at off and returns it with its length.
func (c *hintChunks) entry(off int64) (HintEntry, int64, error) {
	if c.end-off < HintEntryHeaderSize {
		return HintEntry{}, 0, badHint(hintShortEntry, "%d bytes left at %d", c.end-off, off)
	}
	fixed, err := c.window(off, HintEntryHeaderSize)
	if err != nil {
		return HintEntry{}, 0, err
	}
	keySize := int64(binary.LittleEndian.Uint32(fixed[entKeySize:]))
	if keySize < MinKeySize {
		return HintEntry{}, 0, badHint(hintEmptyKey, "entry at %d", off)
	}
	n := HintEntryHeaderSize + keySize
	// Checked before the window may grow the buffer to n.
	if n > c.end-off {
		return HintEntry{}, 0, badHint(hintShortEntry, "entry at %d needs %d bytes, %d left", off, n, c.end-off)
	}
	ent, err := c.window(off, n)
	if err != nil {
		return HintEntry{}, 0, err
	}
	if sum := crc32.ChecksumIEEE(ent[entTimestamp:]); sum != binary.LittleEndian.Uint32(ent[entCRC:]) {
		return HintEntry{}, 0, badHint(hintEntryCRC, "entry at %d", off)
	}
	e := HintEntry{
		Key:         ent[entKey:n:n],
		Timestamp:   binary.LittleEndian.Uint64(ent[entTimestamp:]),
		Type:        RecordType(ent[entType]),
		ValueSize:   binary.LittleEndian.Uint32(ent[entValueSize:]),
		ValueOffset: int64(binary.LittleEndian.Uint64(ent[entValueOffset:])), // negative is caught by tile
	}
	switch {
	case !e.Type.Valid():
		return HintEntry{}, 0, badHint(hintEntryType, "entry at %d has type %d", off, e.Type)
	case e.Type == TypeDelete && e.ValueSize != 0:
		return HintEntry{}, 0, badHint(hintTombValue, "entry at %d has %d value bytes", off, e.ValueSize)
	}
	return e, n, nil
}

// window returns bytes [off, off+n); n is already checked against end.
func (c *hintChunks) window(off, n int64) ([]byte, error) {
	if start := off - c.winOff; c.win != nil && start >= 0 && start+n <= int64(len(c.win)) {
		return c.win[start : start+n], nil
	}
	want := min(max(n, int64(c.chunk)), c.end-off)
	if int64(cap(c.buf)) < want {
		c.buf = make([]byte, want)
	}
	c.win = nil
	if err := readExact(c.r, c.buf[:want], off); err != nil {
		return nil, err
	}
	c.win, c.winOff = c.buf[:want], off
	return c.win[:n], nil
}
