package server

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
)

// Parser limits (ARCHITECTURE §9).
const (
	// DefaultMaxInline is the longest inline request line, without its line
	// ending (64 KiB).
	DefaultMaxInline = 64 << 10
	// DefaultMaxArgs is the most arguments one request may carry.
	DefaultMaxArgs = 8
	// DefaultMaxBulk is the longest bulk string: the engine's default value
	// limit (1 MiB, DD 2.8). The parser does not import the engine; a test
	// keeps the two equal, and the binary sets MaxBulk from its flags.
	DefaultMaxBulk = 1 << 20
)

// maxHeaderLine bounds an array or bulk header line such as "$1048576":
// a type byte, a sign and the 19 digits of the largest int64.
const maxHeaderLine = 21

// bulkChunk is how much of a bulk string is allocated before its bytes
// arrive: a declared length is a claim, not data (ARCHITECTURE §9).
const bulkChunk = 64 << 10

// Limits bounds what ReadRequest accepts, checked before allocating
// (ARCHITECTURE §9).
type Limits struct {
	// MaxInline is the longest inline line, without "\r\n".
	MaxInline int
	// MaxArgs is the most arguments in a request, inline or array.
	MaxArgs int
	// MaxBulk is the longest argument: a bulk string, or a word of an
	// inline line.
	MaxBulk int64
}

// DefaultLimits returns the limits of ARCHITECTURE §9.
func DefaultLimits() Limits {
	return Limits{MaxInline: DefaultMaxInline, MaxArgs: DefaultMaxArgs, MaxBulk: DefaultMaxBulk}
}

// withDefaults fills zero fields and rejects negative ones.
func (l Limits) withDefaults() (Limits, error) {
	if l.MaxInline < 0 || l.MaxArgs < 0 || l.MaxBulk < 0 {
		return l, fmt.Errorf("server: negative parser limit %+v", l)
	}
	def := DefaultLimits()
	if l.MaxInline == 0 {
		l.MaxInline = def.MaxInline
	}
	if l.MaxArgs == 0 {
		l.MaxArgs = def.MaxArgs
	}
	if l.MaxBulk == 0 {
		l.MaxBulk = def.MaxBulk
	}
	return l, nil
}

// ReadRequest reads one request: a RESP2 array of bulk strings, or an inline
// line split on runs of spaces and tabs with no quoting (DD 2.1, DD 2.1.1
// item 3). Array elements are binary-safe. Every line ends in exactly
// "\r\n". Empty inline lines and empty arrays carry no command and are
// skipped, as Redis does.
//
// It returns at least one argument, or an error:
//   - io.EOF if the input ended cleanly, before the first byte of a request;
//   - io.ErrUnexpectedEOF if it ended inside a request;
//   - ErrProtocol, with a detail, for broken framing or a limit;
//   - any other error of r as it is (for example a read deadline).
func ReadRequest(r *bufio.Reader, lim Limits) ([][]byte, error) {
	for {
		first, err := r.Peek(1)
		if err != nil {
			return nil, err
		}
		var args [][]byte
		if first[0] == '*' {
			args, err = readArray(r, lim)
		} else {
			args, err = readInline(r, lim)
		}
		if errors.Is(err, io.EOF) {
			// The request had started: its end is missing.
			err = io.ErrUnexpectedEOF
		}
		if err != nil || len(args) > 0 {
			return args, err
		}
	}
}

// readArray reads "*<n>\r\n" and n bulk strings.
func readArray(r *bufio.Reader, lim Limits) ([][]byte, error) {
	// The peeked '*' guarantees line[0] exists.
	line, err := readLine(r, maxHeaderLine)
	if err != nil {
		return nil, err
	}
	n, ok := parseInt(line[1:])
	if !ok {
		return nil, errProtocol("invalid multibulk length")
	}
	if n <= 0 {
		return nil, nil
	}
	if n > int64(lim.MaxArgs) {
		return nil, errProtocol("too many arguments (%d > %d)", n, lim.MaxArgs)
	}
	args := make([][]byte, n)
	for i := range args {
		if args[i], err = readBulk(r, lim.MaxBulk); err != nil {
			return nil, err
		}
	}
	return args, nil
}

// readBulk reads "$<len>\r\n<len bytes>\r\n". The length is checked against
// the limit before anything is allocated, and memory then grows with the
// bytes that actually arrive, so a huge declared length followed by nothing
// costs one chunk (ARCHITECTURE §9).
func readBulk(r *bufio.Reader, maxBulk int64) ([]byte, error) {
	line, err := readLine(r, maxHeaderLine)
	if err != nil {
		return nil, err
	}
	if len(line) == 0 || line[0] != '$' {
		return nil, errProtocol("expected a bulk string")
	}
	n, ok := parseInt(line[1:])
	if !ok || n < 0 {
		return nil, errProtocol("invalid bulk length")
	}
	if n > maxBulk {
		return nil, errProtocol("bulk length %d exceeds %d", n, maxBulk)
	}
	size := int(n)
	buf := make([]byte, 0, min(size, bulkChunk))
	for len(buf) < size {
		if len(buf) == cap(buf) {
			buf = slices.Grow(buf, min(size-len(buf), len(buf)))
		}
		got, err := io.ReadFull(r, buf[len(buf):min(size, cap(buf))])
		buf = buf[:len(buf)+got]
		if err != nil {
			return nil, err
		}
	}
	var crlf [2]byte
	if _, err := io.ReadFull(r, crlf[:]); err != nil {
		return nil, err
	}
	if crlf != [2]byte{'\r', '\n'} {
		return nil, errProtocol("bulk string not followed by CRLF")
	}
	return buf, nil
}

// readInline reads one line and splits it on runs of spaces and tabs.
func readInline(r *bufio.Reader, lim Limits) ([][]byte, error) {
	line, err := readLine(r, lim.MaxInline)
	if err != nil {
		return nil, err
	}
	var args [][]byte
	for start := 0; start < len(line); {
		for start < len(line) && isBlank(line[start]) {
			start++
		}
		end := start
		for end < len(line) && !isBlank(line[end]) {
			end++
		}
		if end > start {
			if len(args) == lim.MaxArgs {
				return nil, errProtocol("too many arguments (> %d)", lim.MaxArgs)
			}
			// An argument is an argument whatever the form: an inline one
			// obeys the bulk limit too.
			if int64(end-start) > lim.MaxBulk {
				return nil, errProtocol("argument length %d exceeds %d", end-start, lim.MaxBulk)
			}
			args = append(args, line[start:end])
		}
		start = end
	}
	return args, nil
}

func isBlank(b byte) bool { return b == ' ' || b == '\t' }

// readLine reads up to and including "\r\n" and returns the line without
// it. The line may hold at most maxLen bytes before the ending; a longer one
// is a protocol error, found before more than maxLen+2 bytes are kept. The
// result is a fresh slice, safe to keep.
func readLine(r *bufio.Reader, maxLen int) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if len(line)+len(chunk) > maxLen+2 {
			return nil, errProtocol("line longer than %d bytes", maxLen)
		}
		line = append(line, chunk...)
		if err == nil {
			break
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
	}
	n := len(line)
	if n < 2 || line[n-2] != '\r' {
		return nil, errProtocol("line not terminated by CRLF")
	}
	return line[:n-2], nil
}

// parseInt parses an optionally negative decimal int64 with nothing else
// around it; overflow is a failure.
func parseInt(b []byte) (int64, bool) {
	if len(b) > 0 && b[0] == '+' {
		return 0, false
	}
	n, err := strconv.ParseInt(string(b), 10, 64)
	return n, err == nil
}

// Writer encodes RESP2 replies into a buffer. Errors are sticky: after the
// first failure every method does nothing and Flush returns that error, so
// a reply sequence needs one check, at Flush.
type Writer struct {
	bw      *bufio.Writer
	err     error
	scratch []byte
}

// NewWriter returns a Writer that buffers size bytes before writing to w.
func NewWriter(w io.Writer, size int) *Writer {
	return &Writer{bw: bufio.NewWriterSize(w, size)}
}

// Simple writes "+s\r\n". s must not contain CR or LF; callers pass
// constants.
func (w *Writer) Simple(s string) {
	w.str("+")
	w.str(s)
	w.str("\r\n")
}

// Error writes "-ERR <code> <detail>\r\n" (ARCHITECTURE §9). The detail may
// quote client input, so it is cut to maxDetail bytes and every byte that
// is not printable ASCII becomes '?'.
func (w *Writer) Error(code, detail string) {
	w.str("-ERR ")
	w.str(code)
	if detail != "" {
		w.str(" ")
		w.str(printable(detail))
	}
	w.str("\r\n")
}

// Int writes ":n\r\n".
func (w *Writer) Int(n int64) {
	w.header(':', n)
}

// Bulk writes "$<len>\r\n<b>\r\n"; b may hold any bytes.
func (w *Writer) Bulk(b []byte) {
	w.header('$', int64(len(b)))
	w.bytes(b)
	w.str("\r\n")
}

// Null writes the null bulk string "$-1\r\n", the reply for a missing key.
func (w *Writer) Null() {
	w.header('$', -1)
}

// Buffered returns the number of bytes waiting for Flush.
func (w *Writer) Buffered() int {
	return w.bw.Buffered()
}

// Flush writes the buffered replies and returns the first error the Writer
// met.
func (w *Writer) Flush() error {
	if w.err == nil {
		w.err = w.bw.Flush()
	}
	return w.err
}

// header writes "<kind><n>\r\n".
func (w *Writer) header(kind byte, n int64) {
	w.scratch = strconv.AppendInt(append(w.scratch[:0], kind), n, 10)
	w.scratch = append(w.scratch, '\r', '\n')
	w.bytes(w.scratch)
}

func (w *Writer) str(s string) {
	if w.err == nil {
		_, w.err = w.bw.WriteString(s)
	}
}

func (w *Writer) bytes(b []byte) {
	if w.err == nil {
		_, w.err = w.bw.Write(b)
	}
}

// maxDetail bounds an error detail.
const maxDetail = 128

// printable makes s safe inside a one-line reply.
func printable(s string) string {
	out := []byte(s[:min(len(s), maxDetail)])
	for i, c := range out {
		if c < ' ' || c > '~' {
			out[i] = '?'
		}
	}
	return string(out)
}
