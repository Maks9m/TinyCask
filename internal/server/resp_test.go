package server

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// parseAll reads requests from in until an error and returns both.
func parseAll(in string, lim Limits) ([][][]byte, error) {
	r := bufio.NewReaderSize(strings.NewReader(in), 16)
	var reqs [][][]byte
	for {
		args, err := ReadRequest(r, lim)
		if err != nil {
			return reqs, err
		}
		reqs = append(reqs, args)
	}
}

// args builds an argument list from strings.
func args(s ...string) [][]byte {
	out := make([][]byte, len(s))
	for i, a := range s {
		out[i] = []byte(a)
	}
	return out
}

// encode is the RESP array form of a request, as redis-cli sends it.
func encode(a [][]byte) string {
	var b strings.Builder
	fmt.Fprintf(&b, "*%d\r\n", len(a))
	for _, x := range a {
		fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(x), x)
	}
	return b.String()
}

func TestReadRequest_Forms(t *testing.T) {
	t.Parallel()
	lim := DefaultLimits()
	tests := []struct {
		name string
		in   string
		want [][][]byte
	}{
		{"array", "*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$5\r\nvalue\r\n", [][][]byte{args("SET", "k", "value")}},
		{"binary-safe array", "*2\r\n$3\r\nGET\r\n$6\r\na\x00b\r\nc\r\n", [][][]byte{args("GET", "a\x00b\r\nc")}},
		{"empty bulk", "*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$0\r\n\r\n", [][][]byte{args("SET", "k", "")}},
		// DD 2.1: inline lines split on runs of spaces and tabs.
		{"inline", "SET k v\r\n", [][][]byte{args("SET", "k", "v")}},
		{"inline blank runs", "  SET \t k\t\t v  \r\n", [][][]byte{args("SET", "k", "v")}},
		// DD 2.1.1 item 3: no quote handling.
		{"inline quotes are bytes", "SET \"a b\" c\r\n", [][][]byte{args("SET", "\"a", "b\"", "c")}},
		{"empty lines skipped", "\r\n  \r\nPING\r\n", [][][]byte{args("PING")}},
		{"empty arrays skipped", "*0\r\n*-1\r\nPING\r\n", [][][]byte{args("PING")}},
		{"pipeline mixes forms", "PING\r\n*1\r\n$4\r\nPING\r\nGET k\r\n",
			[][][]byte{args("PING"), args("PING"), args("GET", "k")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseAll(tt.in, lim)
			require.ErrorIs(t, err, io.EOF)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestReadRequest_ProtocolErrors(t *testing.T) {
	t.Parallel()
	lim := DefaultLimits()
	tests := []struct{ name, in string }{
		{"bad array length", "*x\r\n"},
		{"empty array length", "*\r\n"},
		{"plus sign", "*+1\r\n$4\r\nPING\r\n"},
		{"array length overflow", "*99999999999999999999\r\n"},
		{"header too long", "*000000000000000000000001\r\n"},
		{"not a bulk", "*1\r\n:4\r\n"},
		{"empty bulk header", "*1\r\n\r\n"},
		// An empty length must be refused before its first byte is read.
		{"empty bulk length", "*1\r\n$\r\n"},
		{"negative bulk", "*1\r\n$-1\r\n"},
		{"bulk length overflow", "*1\r\n$99999999999999999999\r\n"},
		{"bulk without CRLF", "*1\r\n$4\r\nPINGxx"},
		{"header with bare LF", "*1\n$4\r\nPING\r\n"},
		{"inline with bare LF", "PING\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := parseAll(tt.in, lim)
			require.ErrorIs(t, err, ErrProtocol)
			assert.NotEmpty(t, protocolDetail(err))
		})
	}
}

// TestReadRequest_BulkLargerThanChunk (DD 2.8.2, ARCHITECTURE §9): a bulk
// longer than the read chunk is read whole, the buffer growing as it fills.
func TestReadRequest_BulkLargerThanChunk(t *testing.T) {
	t.Parallel()
	value := strings.Repeat("v", 2*bulkChunk+5)
	got, err := parseAll(encode(args("SET", "k", value)), DefaultLimits())
	require.ErrorIs(t, err, io.EOF, "parseAll stops at the clean end of the input")
	require.Len(t, got, 1)
	assert.Equal(t, args("SET", "k", value), got[0])
}

// TestPrintable_KeepsOnlyPrintableASCII: error details keep ' ' through '~'
// and replace every other byte with '?', so a reply stays one line.
func TestPrintable_KeepsOnlyPrintableASCII(t *testing.T) {
	t.Parallel()
	assert.Equal(t, " a~", printable(" a~"))
	assert.Equal(t, "??", printable("\x1f\x7f"))
	assert.Len(t, printable(strings.Repeat("x", maxDetail+10)), maxDetail)
}

// Each limit is accepted at its value and rejected one above (ARCHITECTURE §9).
func TestReadRequest_Limits(t *testing.T) {
	t.Parallel()
	lim := Limits{MaxInline: 20, MaxArgs: 3, MaxBulk: 10}
	bulk := func(n int) string { return encode(args("SET", "k", strings.Repeat("v", n))) }
	// Padded with blanks so only the line length is at its limit.
	inline := func(n int) string { return "GET" + strings.Repeat(" ", n-len("GETk")) + "k\r\n" }
	inlineArgs := func(n int) string { return strings.TrimSpace(strings.Repeat("a ", n)) + "\r\n" }
	tests := []struct {
		name   string
		at, up string
	}{
		{"bulk length", bulk(10), bulk(11)},
		{"array elements", encode(args("a", "b", "c")), encode(args("a", "b", "c", "d"))},
		{"inline line", inline(20), inline(21)},
		{"inline arguments", inlineArgs(3), inlineArgs(4)},
		{"inline argument length", "GET " + strings.Repeat("k", 10) + "\r\n", "GET " + strings.Repeat("k", 11) + "\r\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseAll(tt.at, lim)
			require.ErrorIs(t, err, io.EOF)
			require.Len(t, got, 1)

			_, err = parseAll(tt.up, lim)
			require.ErrorIs(t, err, ErrProtocol)
		})
	}
}

// A huge declared length followed by no data is a truncated request, and it
// must not allocate the declared size first (DD 2.1, ARCHITECTURE §9).
func TestReadRequest_HugeDeclaredLength(t *testing.T) {
	const declared = 1 << 30
	lim := Limits{MaxInline: DefaultMaxInline, MaxArgs: DefaultMaxArgs, MaxBulk: declared}
	in := fmt.Sprintf("*1\r\n$%d\r\nabc", declared)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := parseAll(in, lim)
	runtime.ReadMemStats(&after)

	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(1<<20), "allocated for an unsent bulk")

	// One above the limit is refused before reading on.
	_, err = parseAll(fmt.Sprintf("*1\r\n$%d\r\n", declared+1), lim)
	require.ErrorIs(t, err, ErrProtocol)
	// The same for the element count.
	_, err = parseAll("*1000000000\r\n", lim)
	require.ErrorIs(t, err, ErrProtocol)
}

// A clean EOF is told apart from a request cut at any byte.
func TestReadRequest_TruncatedAtEveryByte(t *testing.T) {
	t.Parallel()
	samples := []string{
		"*3\r\n$3\r\nSET\r\n$3\r\nkey\r\n$5\r\nv\x00l\r\n\r\n",
		"SET key value\r\n",
	}
	for _, sample := range samples {
		for cut := range len(sample) {
			got, err := parseAll(sample[:cut], DefaultLimits())
			assert.Empty(t, got, "cut %d of %q", cut, sample)
			if cut == 0 {
				assert.ErrorIs(t, err, io.EOF, "empty input")
				continue
			}
			assert.ErrorIs(t, err, io.ErrUnexpectedEOF, "cut %d of %q", cut, sample)
		}
		got, err := parseAll(sample, DefaultLimits())
		require.ErrorIs(t, err, io.EOF)
		assert.Len(t, got, 1)
	}
}

// errReader fails with its error once the data is used up.
type errReader struct {
	data []byte
	err  error
}

func (r *errReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func TestReadRequest_PassesReaderErrors(t *testing.T) {
	t.Parallel()
	for _, in := range []string{"", "*1\r\n$4\r\nPI", "PI"} {
		r := bufio.NewReader(&errReader{data: []byte(in), err: assert.AnError})
		_, err := ReadRequest(r, DefaultLimits())
		require.ErrorIs(t, err, assert.AnError, "input %q", in)
	}
}

func TestLimitsWithDefaults(t *testing.T) {
	t.Parallel()
	got, err := Limits{}.withDefaults()
	require.NoError(t, err)
	assert.Equal(t, DefaultLimits(), got)

	custom := Limits{MaxInline: 1, MaxArgs: 2, MaxBulk: 3}
	got, err = custom.withDefaults()
	require.NoError(t, err)
	assert.Equal(t, custom, got)

	for _, bad := range []Limits{{MaxInline: -1}, {MaxArgs: -1}, {MaxBulk: -1}} {
		_, err := bad.withDefaults()
		assert.Error(t, err, "%+v", bad)
	}
}

func TestWriter(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		write func(w *Writer)
		want  string
	}{
		{"simple", func(w *Writer) { w.Simple("OK") }, "+OK\r\n"},
		{"error", func(w *Writer) { w.Error("busy", "a compaction is running") }, "-ERR busy a compaction is running\r\n"},
		{"error without detail", func(w *Writer) { w.Error("internal", "") }, "-ERR internal\r\n"},
		{"error detail sanitized", func(w *Writer) { w.Error("x", "a\r\nb\x00\xff") }, "-ERR x a??b??\r\n"},
		{"error detail cut", func(w *Writer) { w.Error("x", strings.Repeat("d", maxDetail+5)) },
			"-ERR x " + strings.Repeat("d", maxDetail) + "\r\n"},
		{"int", func(w *Writer) { w.Int(1); w.Int(0); w.Int(-7) }, ":1\r\n:0\r\n:-7\r\n"},
		{"bulk", func(w *Writer) { w.Bulk([]byte("a\r\n\x00")) }, "$4\r\na\r\n\x00\r\n"},
		{"empty bulk", func(w *Writer) { w.Bulk(nil) }, "$0\r\n\r\n"},
		{"null", func(w *Writer) { w.Null() }, "$-1\r\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			w := NewWriter(&out, 64)
			tt.write(w)
			assert.Equal(t, len(tt.want), w.Buffered()+out.Len())
			require.NoError(t, w.Flush())
			assert.Equal(t, tt.want, out.String())
		})
	}
}

// failingWriter accepts limit bytes, then fails.
type failingWriter struct{ limit int }

func (f *failingWriter) Write(p []byte) (int, error) {
	if len(p) > f.limit {
		n := f.limit
		f.limit = 0
		return n, assert.AnError
	}
	f.limit -= len(p)
	return len(p), nil
}

// The first write error sticks and is returned by Flush.
func TestWriter_StickyError(t *testing.T) {
	t.Parallel()
	w := NewWriter(&failingWriter{limit: 3}, 16)
	w.Bulk(bytes.Repeat([]byte("x"), 64))
	w.Simple("OK")
	err := w.Flush()
	require.ErrorIs(t, err, assert.AnError)
	assert.True(t, errors.Is(w.Flush(), assert.AnError), "error must stick")
}
