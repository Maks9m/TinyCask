package server

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"testing"
)

// FuzzParseRequest feeds arbitrary bytes to the network parser (DD 3.4). It
// must never panic, must stop with one of its documented errors, must keep
// every request inside the limits, and re-encoding a request as a RESP array
// must parse back to the same arguments.
func FuzzParseRequest(f *testing.F) {
	seeds := []string{
		"PING\r\n",
		"SET k v\r\n",
		"  GET \t k \r\n",
		"*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$3\r\na\x00b\r\n",
		"*0\r\n*-1\r\nPING\r\n",
		"*1\r\n$1048576\r\n",
		"*9\r\n",
		"*1\r\n$-1\r\n",
		"*1\r\n$4\r\nPINGxx",
		"PING\n",
		"\r\n\r\n",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	lim := Limits{MaxInline: 256, MaxArgs: 4, MaxBulk: 64}

	f.Fuzz(func(t *testing.T, data []byte) {
		r := bufio.NewReaderSize(bytes.NewReader(data), 16)
		for {
			req, err := ReadRequest(r, lim)
			if err != nil {
				if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, ErrProtocol) {
					t.Fatalf("undocumented error %v", err)
				}
				return
			}
			checkRequest(t, req, lim)
		}
	})
}

// checkRequest asserts the limits and the round trip of one parsed request.
func checkRequest(t *testing.T, req [][]byte, lim Limits) {
	t.Helper()
	if len(req) == 0 || len(req) > lim.MaxArgs {
		t.Fatalf("request has %d arguments, limit %d", len(req), lim.MaxArgs)
	}
	for _, a := range req {
		if int64(len(a)) > lim.MaxBulk {
			t.Fatalf("argument of %d bytes, limit %d", len(a), lim.MaxBulk)
		}
	}
	again, err := ReadRequest(bufio.NewReader(bytes.NewReader([]byte(encode(req)))), lim)
	if err != nil {
		t.Fatalf("re-encoded request failed: %v", err)
	}
	if len(again) != len(req) {
		t.Fatalf("round trip: %q became %q", req, again)
	}
	for i := range req {
		if !bytes.Equal(req[i], again[i]) {
			t.Fatalf("round trip: %q became %q", req, again)
		}
	}
}
