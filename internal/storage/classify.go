package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
)

// StopClass is the verdict on an early scan stop (DD 2.4.4).
type StopClass uint8

const (
	// TornTail: no valid record starts anywhere after the stop, so the bytes
	// from the stop on are an unfinished write (or zeros or garbage left by
	// a power loss). Recovery may cut it, but only in the newest seg_ file.
	TornTail StopClass = iota + 1
	// Damaged: a valid record starts after the stop, so acknowledged data
	// lies beyond the bad bytes. Open must fail with ErrCorrupt.
	Damaged
)

// String implements fmt.Stringer.
func (c StopClass) String() string {
	switch c {
	case TornTail:
		return "torn tail"
	case Damaged:
		return "damaged"
	}
	return fmt.Sprintf("StopClass(%d)", uint8(c))
}

// ClassifyStop applies the search rule of DD 2.4.4 to the first size bytes of
// r, after a scan stopped at stopOffset: Damaged if a whole valid record
// (structure rules plus CRC, DD 2.2.1) starts at any offset in
// (stopOffset, size), TornTail otherwise.
//
// It is a pure function of the bytes and reads in bounded chunks: memory use
// does not depend on the file size or on any length read from it. An error
// is an I/O failure and says nothing about the bytes.
func ClassifyStop(r io.ReaderAt, stopOffset, size int64) (StopClass, error) {
	return classifyStop(r, stopOffset, size, DefaultScanChunkSize)
}

// classifyStop is ClassifyStop with a chosen chunk size, so tests can show
// the verdict does not depend on it.
func classifyStop(r io.ReaderAt, stopOffset, size int64, chunk int) (StopClass, error) {
	if stopOffset < 0 || stopOffset > size {
		return 0, fmt.Errorf("storage: classify stop: offset %d outside the %d-byte file", stopOffset, size)
	}
	c := &classifier{r: r, size: size, buf: make([]byte, max(chunk, HeaderSize)+HeaderSize)}
	for start := stopOffset + 1; start+HeaderSize <= size; {
		// Load a window of headers; it overlaps the next by HeaderSize-1 bytes
		// so a header straddling the boundary is seen whole.
		n, err := c.read(c.buf, start)
		if err != nil {
			return 0, err
		}
		last := start + int64(n) - HeaderSize // last offset with a whole header in the window
		for p := start; p <= last; p++ {
			ok, err := c.validAt(p, c.buf[p-start:n])
			if err != nil {
				return 0, err
			}
			if ok {
				return Damaged, nil
			}
		}
		start = last + 1
	}
	return TornTail, nil
}

// classifier holds the reader and the scratch buffers of one ClassifyStop.
type classifier struct {
	r       io.ReaderAt
	size    int64
	buf     []byte // window of candidate headers
	scratch []byte // streams the CRC of a record longer than the window
}

// validAt reports whether a whole valid record starts at p. win holds the
// file bytes from p on, at least HeaderSize of them.
func (c *classifier) validAt(p int64, win []byte) (bool, error) {
	h, err := DecodeHeader(win[:HeaderSize])
	if err != nil {
		return false, nil
	}
	n := h.RecordSize()
	if n > c.size-p {
		return false, nil // DD 2.2.1 rule 4: the record must fit in the file
	}
	if n <= int64(len(win)) {
		return crc32.ChecksumIEEE(win[offTimestamp:n]) == h.CRC, nil
	}
	return c.streamedCRCMatches(p, n, binary.LittleEndian.Uint32(win[offCRC:]))
}

// streamedCRCMatches computes the CRC of the record at [p, p+n) in chunks of
// the window size, so a long record never needs a buffer of its own size.
func (c *classifier) streamedCRCMatches(p, n int64, want uint32) (bool, error) {
	if c.scratch == nil {
		c.scratch = make([]byte, len(c.buf))
	}
	var sum uint32
	for off, end := p+offTimestamp, p+n; off < end; {
		m, err := c.read(c.scratch[:min(int64(len(c.scratch)), end-off)], off)
		if err != nil {
			return false, err
		}
		sum = crc32.Update(sum, crc32.IEEETable, c.scratch[:m])
		off += int64(m)
	}
	return sum == want, nil
}

// read fills up to len(p) bytes at off, never past size, and returns how many
// it read. Fewer bytes than asked while still inside size is a reader fault.
func (c *classifier) read(p []byte, off int64) (int, error) {
	want := min(int64(len(p)), c.size-off)
	m, err := c.r.ReadAt(p[:want], off)
	if int64(m) == want {
		return m, nil
	}
	if err == nil || errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	return 0, fmt.Errorf("storage: classify stop: read %d bytes at %d: got %d: %w", want, off, m, err)
}
