package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// requireRedisEnv makes a missing redis-server a failure instead of a skip;
// CI sets it, so the comparison always runs there (DD 3.2).
const requireRedisEnv = "TINYCASK_REQUIRE_REDIS"

// startRedis starts redis-server from the PATH on a free 127.0.0.1 port,
// without persistence, and returns its address. Without redis-server the
// test is skipped, unless requireRedisEnv is "1" (DD 3.2).
func startRedis(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("redis-server")
	if err != nil {
		if os.Getenv(requireRedisEnv) == "1" {
			t.Fatalf("redis-server is not on the PATH and %s=1", requireRedisEnv)
		}
		t.Skipf("redis-server is not on the PATH (set %s=1 to fail instead)", requireRedisEnv)
	}
	port := freePort(t)
	cmd := exec.Command(bin, "--port", strconv.Itoa(port), "--bind", "127.0.0.1",
		"--save", "", "--appendonly", "no", "--dir", t.TempDir())
	ready := &readyWriter{marker: "Ready to accept connections", ready: make(chan struct{})}
	cmd.Stdout = ready
	require.NoError(t, cmd.Start())
	var waitErr error // written before done is closed, read only after
	done := make(chan struct{})
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		select {
		case <-done: // exited on its own; the test has failed already
		default:
			// Killed, not stopped: nothing is persisted.
			assert.NoError(t, cmd.Process.Kill())
			<-done
		}
	})

	// Redis logs the marker once it accepts connections; waiting for it
	// replaces any polling of the port.
	select {
	case <-ready.ready:
	case <-done:
		t.Fatalf("redis-server exited before it was ready (%v): %s", waitErr, ready.text())
	case <-time.After(guard):
		t.Fatal("redis-server did not become ready")
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
}

// readyWriter collects a process's output and closes ready once the
// output contains marker.
type readyWriter struct {
	marker string
	ready  chan struct{}

	mu   sync.Mutex // guards buf and seen
	buf  strings.Builder
	seen bool
}

func (w *readyWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	if !w.seen && strings.Contains(w.buf.String(), w.marker) {
		w.seen = true
		close(w.ready)
	}
	return len(p), nil
}

func (w *readyWriter) text() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// freePort returns a port no listener held a moment ago.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr, ok := ln.Addr().(*net.TCPAddr)
	require.True(t, ok, "a TCP listener has a TCP address")
	require.NoError(t, ln.Close())
	return addr.Port
}

// readReply reads exactly one RESP2 reply and returns its raw bytes, so a
// reply is compared without waiting for the connection to go quiet.
func readReply(br *bufio.Reader) (string, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return line, err
	}
	if len(line) < 3 || !strings.HasSuffix(line, "\r\n") {
		return line, fmt.Errorf("malformed reply line %q", line)
	}
	switch line[0] {
	case '+', '-', ':':
		return line, nil
	case '$', '*':
		n, err := strconv.Atoi(line[1 : len(line)-2])
		if err != nil {
			return line, fmt.Errorf("reply length in %q: %w", line, err)
		}
		if n < 0 {
			return line, nil
		}
		if line[0] == '$' {
			body := make([]byte, n+2)
			_, err := io.ReadFull(br, body)
			return line + string(body), err
		}
		out := line
		for range n {
			elem, err := readReply(br)
			out += elem
			if err != nil {
				return out, err
			}
		}
		return out, nil
	default:
		return line, fmt.Errorf("unknown reply type in %q", line)
	}
}

// replies sends each request on one new connection to addr and returns the
// replies, one per request.
func replies(t *testing.T, addr string, reqs []string) []string {
	t.Helper()
	cl := dial(t, addr)
	out := make([]string, 0, len(reqs))
	for _, req := range reqs {
		_, err := io.WriteString(cl.c, req)
		require.NoError(t, err, "send %q to %s", req, addr)
		reply, err := readReply(cl.br)
		require.NoError(t, err, "reply of %s to %q", addr, req)
		out = append(out, reply)
	}
	return out
}

// resp is the RESP array form of a request.
func resp(args ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(a), a)
	}
	return b.String()
}

// DD 2.1.1, DD 3.2: the replies DD 2.1.1 says match Redis are compared with
// a running redis-server byte for byte, in the inline and the RESP form:
// GET of a missing key, SET and GET, DEL then DEL again, PING, PING msg and
// QUIT.
func TestRedis_SameRepliesAsRedis(t *testing.T) {
	t.Parallel()
	redis := startRedis(t)
	tiny := startServe(t, simfs.New())

	sessions := map[string][]string{
		"inline": {
			"GET missing\r\n", "SET k v\r\n", "GET k\r\n", "DEL k\r\n", "DEL k\r\n", "GET k\r\n",
			"PING\r\n", "PING msg\r\n", "ping\r\n", "QUIT\r\n",
		},
		"resp": {
			resp("GET", "missing"), resp("SET", "k", "v\r\nwith CRLF"), resp("GET", "k"),
			resp("SET", "empty", ""), resp("GET", "empty"),
			resp("DEL", "k"), resp("DEL", "k"), resp("PING"), resp("PING", "hello world"),
			resp("QUIT"),
		},
	}
	for name, reqs := range sessions {
		t.Run(name, func(t *testing.T) {
			want := replies(t, redis, reqs)
			got := replies(t, tiny, reqs)
			for i, req := range reqs {
				assert.Equal(t, want[i], got[i], "reply to %q", req)
			}
		})
	}
}

// DD 2.1.1, DD 3.2: each listed difference from Redis is checked against
// TinyCask's own expected reply, and Redis is shown to answer otherwise, so
// the list stays a list of real differences.
func TestRedis_ListedDifferences(t *testing.T) {
	t.Parallel()
	redis := startRedis(t)
	tiny := startServe(t, simfs.New())

	tests := []struct {
		item string
		req  string
		want string
	}{
		{"1: empty key", resp("SET", "", "v"), "-ERR invalid_argument empty key\r\n"},
		{"2: DEL of two keys", "DEL a b\r\n", "-ERR invalid_argument wrong number of arguments for 'del'\r\n"},
		{"3: quotes in an inline request", "SET \"a b\" c\r\n",
			"-ERR invalid_argument wrong number of arguments for 'set'\r\n"},
		{"4: PUT alias", "PUT k v\r\n", "+OK\r\n"},
		{"4: DELETE alias", "DELETE absent\r\n", ":0\r\n"},
		{"5: CONFIG", "CONFIG GET save\r\n", "-ERR unknown_command 'CONFIG'\r\n"},
		{"6: COMPACT", "COMPACT\r\n", "+OK\r\n"},
		{"8: LF-only inline line", "PING\n", "-ERR protocol line not terminated by CRLF\r\n"},
		{"8: length with a leading zero", "*1\r\n$04\r\nPING\r\n", "+PONG\r\n"},
		{"10: SET with an extra argument", "SET a b c\r\n",
			"-ERR invalid_argument wrong number of arguments for 'set'\r\n"},
	}
	for _, tt := range tests {
		t.Run(tt.item, func(t *testing.T) {
			got := replies(t, tiny, []string{tt.req})[0]
			assert.Equal(t, tt.want, got, "TinyCask's reply to %q", tt.req)
			assert.NotEqual(t, got, replies(t, redis, []string{tt.req})[0],
				"Redis answers %q the same way; DD 2.1.1 lists it as a difference", tt.req)
		})
	}
}
