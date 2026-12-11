package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/engine"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// The rows of DD 2.8 and DD 2.1.1 item 9 through the socket to the real
// engine, with the limits the flags set, not a fake store's.

// startServe runs serve on fsys with -dir /data and args, on 127.0.0.1:0,
// and returns the address. Cleanup stops it and requires a clean exit.
func startServe(t *testing.T, fsys *simfs.SimFS, args ...string) string {
	t.Helper()
	cfg, err := parseConfig(append([]string{"-dir", "/data"}, args...), io.Discard)
	require.NoError(t, err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		served <- serve(ctx, fsys, cfg, func() (net.Listener, error) { return ln, nil }, slog.New(slog.DiscardHandler))
	}()
	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-served)
	})
	return ln.Addr().String()
}

// set is the RESP array form of SET key value, which carries any bytes.
func set(key, value string) string {
	return fmt.Sprintf("*3\r\n$3\r\nSET\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(key), key, len(value), value)
}

func get(key string) string { return fmt.Sprintf("*2\r\n$3\r\nGET\r\n$%d\r\n%s\r\n", len(key), key) }

func bulkReply(s string) string { return fmt.Sprintf("$%d\r\n%s\r\n", len(s), s) }

// DD 2.8.2 with the default limits: a key of exactly 1,024 bytes and a
// value of exactly 1 MiB are stored; a key of 1,025 bytes is refused by the
// engine, and the connection stays open.
func TestServer_DefaultLimitsThroughTheEngine(t *testing.T) {
	t.Parallel()
	cl := dial(t, startServe(t, simfs.New()))
	key1024, key1025 := strings.Repeat("k", 1024), strings.Repeat("k", 1025)
	value1MiB := strings.Repeat("v", 1<<20)

	cl.do(set(key1024, "v"), "+OK\r\n")
	cl.do(get(key1024), bulkReply("v"))
	cl.do(set(key1025, "v"), "-ERR invalid_argument key too large\r\n")
	cl.do(get(key1025), "$-1\r\n")
	cl.do(set("big", value1MiB), "+OK\r\n")
	cl.do(get("big"), bulkReply(value1MiB))
	cl.do("PING\r\n", "+PONG\r\n")
}

// DD 2.1.1 item 9: with -max-value-size below -max-key-size, the bulk limit
// is the key limit (1 KiB). A value within it but above the value limit is
// refused by the engine and the connection stays open; a bulk string above
// the bulk limit is a protocol error that closes the connection.
func TestServer_ValueAboveLimit(t *testing.T) {
	t.Parallel()
	addr := startServe(t, simfs.New(), "-max-value-size", "512B")
	cl := dial(t, addr)

	cl.do(set("k", strings.Repeat("v", 512)), "+OK\r\n")
	cl.do(set("k", strings.Repeat("v", 513)), "-ERR invalid_argument value too large\r\n")
	cl.do(get("k"), bulkReply(strings.Repeat("v", 512)))
	cl.do("PING\r\n", "+PONG\r\n")

	// Only the header: the server refuses the length before it reads the
	// payload, and unread bytes would turn its close into a reset.
	cl.do("*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$1025\r\n", "-ERR protocol bulk length 1025 exceeds 1024\r\n")
	_, err := cl.br.ReadByte()
	require.ErrorIs(t, err, io.EOF, "the connection is closed after a protocol error")

	other := dial(t, addr)
	other.do(get("k"), bulkReply(strings.Repeat("v", 512)))
}

// DD 2.3.3.2, DD 2.3.1.7 through the socket: after a failed fsync every
// write is answered read_only (DEL of a present key too), reads still work,
// and INFO reports read_only:1.
func TestServer_ReadOnlyEngine(t *testing.T) {
	t.Parallel()
	fsys := simfs.New()
	cl := dial(t, startServe(t, fsys, "-sync", "always"))
	cl.do("SET a 1\r\n", "+OK\r\n")

	fsys.FailNth(simfs.OpSync, 1, nil)
	cl.do("SET b 2\r\n", "-ERR read_only the store refuses writes\r\n")
	cl.do("SET c 3\r\n", "-ERR read_only the store refuses writes\r\n")
	cl.do("DEL a\r\n", "-ERR read_only the store refuses writes\r\n")
	cl.do("GET a\r\n", bulkReply("1"))
	assert.Contains(t, cl.readBulk("INFO\r\n"), "read_only:1\r\n")
}

// DD 2.3.3.4 and DD 2.3.2.4 through the socket: a GET whose disk read
// fails is answered io_error (no byte was checked) and the next GET reads
// the value; a GET of a stored value with a flipped byte is answered
// corrupt. Neither closes the connection, and other keys still read.
func TestServer_GetReadFailureAndDamageThroughTheEngine(t *testing.T) {
	t.Parallel()
	fsys := simfs.New()
	cl := dial(t, startServe(t, fsys, "-sync", "always"))
	cl.do("SET a apple\r\n", "+OK\r\n")
	cl.do("SET b banana\r\n", "+OK\r\n")

	fsys.FailNth(simfs.OpReadAt, 1, nil)
	cl.do("GET a\r\n", "-ERR io_error a disk operation failed, see the server log\r\n")
	cl.do("GET a\r\n", bulkReply("apple"))

	// The first record is a's: a 21-byte header (DD 2.2.1), the key, then
	// the value. Flip the value's last byte.
	flipByteAt(t, fsys, "/data/seg_0000000001.data", int64(21+len("a")+len("apple")-1))
	cl.do("GET a\r\n", "-ERR corrupt stored data failed validation\r\n")
	cl.do("GET b\r\n", bulkReply("banana"))
}

// flipByteAt inverts byte off of the file at path in place, through a
// second handle on the same file.
func flipByteAt(t *testing.T, fsys *simfs.SimFS, path string, off int64) {
	t.Helper()
	f, err := fsys.Open(path)
	require.NoError(t, err)
	size, err := f.Size()
	require.NoError(t, err)
	data := make([]byte, size)
	_, err = f.ReadAt(data, 0)
	require.NoError(t, err)
	data[off] ^= 0xff
	require.NoError(t, f.Truncate(0))
	_, err = f.Write(data)
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

// DD 2.3.1.5 through the socket: two clients write one key at once. Every
// SET is acknowledged, the value a GET then returns is one a client wrote,
// and the same value is there after a reopen, since the log order and the
// KeyDir order agree.
func TestServer_TwoClientsWriteOneKey(t *testing.T) {
	t.Parallel()
	fsys := simfs.New()
	cfg, err := parseConfig([]string{"-dir", "/data", "-sync", "always", "-max-segment-size", "4KiB"}, io.Discard)
	require.NoError(t, err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		served <- serve(ctx, fsys, cfg, func() (net.Listener, error) { return ln, nil }, slog.New(slog.DiscardHandler))
	}()

	const writes = 200
	clients := []*client{dial(t, ln.Addr().String()), dial(t, ln.Addr().String())}
	var wg sync.WaitGroup
	for i, cl := range clients {
		wg.Go(func() { // assert, not require: this is not the test's goroutine
			reply := make([]byte, len("+OK\r\n"))
			for n := range writes {
				_, werr := io.WriteString(cl.c, set("k", fmt.Sprintf("c%d-%03d", i, n)))
				if !assert.NoError(t, werr) {
					return
				}
				_, rerr := io.ReadFull(cl.br, reply)
				if !assert.NoError(t, rerr) || !assert.Equal(t, "+OK\r\n", string(reply)) {
					return
				}
			}
		})
	}
	wg.Wait()
	last := clients[0].readBulk(get("k"))
	assert.Contains(t, []string{fmt.Sprintf("c0-%03d", writes-1), fmt.Sprintf("c1-%03d", writes-1)}, last,
		"the key holds the last write of one of the clients")
	cancel()
	require.NoError(t, <-served)

	eng, err := engine.Open(fsys, "/data", engine.Options{})
	require.NoError(t, err)
	got, err := eng.Get([]byte("k"))
	require.NoError(t, err)
	assert.Equal(t, last, string(got), "the same value after a reopen")
	require.NoError(t, eng.Close())
}
