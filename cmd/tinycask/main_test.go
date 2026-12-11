package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/engine"
	"github.com/Maks9m/TinyCask/internal/server"
	"github.com/Maks9m/TinyCask/internal/vfs"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// guard bounds every blocking step, so a bug fails instead of hanging.
const guard = 10 * time.Second

func TestRun_Flags(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string // prefix the output must start with; "" means empty
		wantStderr bool   // whether a diagnostic is expected on stderr
	}{
		{name: "version flag", args: []string{"-version"}, wantCode: exitOK, wantStdout: "tinycask " + version},
		{name: "double-dash version flag", args: []string{"--version"}, wantCode: exitOK, wantStdout: "tinycask " + version},
		{name: "help", args: []string{"-h"}, wantCode: exitOK, wantStderr: true},
		{name: "unknown flag", args: []string{"-bogus"}, wantCode: exitUsage, wantStderr: true},
		{name: "stray argument", args: []string{"serve"}, wantCode: exitUsage, wantStderr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			dir := filepath.Join(t.TempDir(), "data")

			code := run(stoppedContext(), append(tt.args, "-dir", dir), &stdout, &stderr)

			assert.Equal(t, tt.wantCode, code)
			if tt.wantStdout == "" {
				assert.Empty(t, stdout.String())
			} else {
				assert.True(t, strings.HasPrefix(stdout.String(), tt.wantStdout),
					"stdout %q does not start with %q", stdout.String(), tt.wantStdout)
			}
			assert.Equal(t, tt.wantStderr, stderr.Len() > 0, "stderr: %q", stderr.String())
			assert.NoDirExists(t, dir)
		})
	}
}

// stoppedContext is already canceled. A flag value run accepts by mistake
// then opens, serves and stops at once, so the case fails promptly instead
// of serving until the test binary's timeout.
func stoppedContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// failWriter fails every write, to check that output errors are not ignored.
type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, assert.AnError }

func TestRun_VersionWriteError(t *testing.T) {
	t.Parallel()
	var stderr bytes.Buffer
	code := run(context.Background(), []string{"-version"}, failWriter{}, &stderr)
	assert.Equal(t, exitFailure, code)
}

// ARCHITECTURE §12: invalid or contradictory values are a usage error
// before the data directory is touched.
func TestRun_InvalidValues(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
		flag string // named in the diagnostic
	}{
		{"unknown sync policy", []string{"-sync", "sometimes"}, "-sync"},
		{"sync interval with sync always", []string{"-sync", "always", "-sync-interval", "1s"}, "-sync-interval"},
		{"sync interval with sync never", []string{"-sync", "never", "-sync-interval", "2s"}, "-sync-interval"},
		{"zero sync interval", []string{"-sync-interval", "0"}, "-sync-interval"},
		{"zero segment size", []string{"-max-segment-size", "0"}, "-max-segment-size"},
		{"bad size unit", []string{"-max-segment-size", "12XB"}, "-max-segment-size"},
		{"negative size", []string{"-max-segment-size", "-1"}, "-max-segment-size"},
		{"overflowing size", []string{"-max-segment-size", "9999999999GiB"}, "-max-segment-size"},
		{"zero key size", []string{"-max-key-size", "0"}, "-max-key-size"},
		{"key size over uint32", []string{"-max-key-size", "4GiB"}, "-max-key-size"},
		{"zero value size", []string{"-max-value-size", "0B"}, "-max-value-size"},
		{"value size over uint32", []string{"-max-value-size", "5GiB"}, "-max-value-size"},
		{"zero compact ratio", []string{"-compact-ratio", "0"}, "-compact-ratio"},
		{"compact ratio above 1", []string{"-compact-ratio", "1.5"}, "-compact-ratio"},
		{"NaN compact ratio", []string{"-compact-ratio", "NaN"}, "-compact-ratio"},
		{"zero compact min bytes", []string{"-compact-min-bytes", "0"}, "-compact-min-bytes"},
		{"zero compact max bytes", []string{"-compact-max-bytes", "0"}, "-compact-max-bytes"},
		{"negative compact max bytes", []string{"-compact-max-bytes", "-1KiB"}, "-compact-max-bytes"},
		{"negative compact interval", []string{"-compact-interval", "-1s"}, "-compact-interval"},
		{"zero max conns", []string{"-max-conns", "0"}, "-max-conns"},
		{"zero idle timeout", []string{"-idle-timeout", "0"}, "-idle-timeout"},
		{"negative idle timeout", []string{"-idle-timeout", "-1m"}, "-idle-timeout"},
		{"bad address", []string{"-addr", "nonsense"}, "-addr"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			dir := filepath.Join(t.TempDir(), "data")

			code := run(stoppedContext(), append(tt.args, "-dir", dir), &stdout, &stderr)

			assert.Equal(t, exitUsage, code)
			assert.Contains(t, stderr.String(), tt.flag)
			assert.NoDirExists(t, dir)
		})
	}

	var stderr bytes.Buffer
	assert.Equal(t, exitUsage, run(context.Background(), []string{"-dir", ""}, io.Discard, &stderr))
	assert.Contains(t, stderr.String(), "-dir")
}

// The defaults are those of ARCHITECTURE §12 and DD 2.8.
func TestParseConfig_Defaults(t *testing.T) {
	t.Parallel()
	cfg, err := parseConfig(nil, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, ":6380", cfg.addr)
	assert.Equal(t, "./data", cfg.dir)
	assert.Equal(t, engine.Options{
		MaxSegmentSize:  64 << 20,
		MaxKeySize:      1 << 10,
		MaxValueSize:    1 << 20,
		Sync:            engine.SyncInterval,
		SyncInterval:    time.Second,
		CompactRatio:    0.5,
		CompactMinBytes: 16 << 20,
		CompactMaxBytes: 256 << 20,
		CompactInterval: 10 * time.Second,
	}, cfg.engine)
	assert.Equal(t, server.Options{
		Limits:      server.Limits{MaxInline: 64 << 10, MaxArgs: 8, MaxBulk: 1 << 20},
		MaxConns:    1024,
		IdleTimeout: 5 * time.Minute,
	}, cfg.server)
}

// DD 2.8.1: every parameter of the DD 2.8 table has a flag, including the
// step-window budget and the idle timeout, and each flag reaches its option.
func TestParseConfig_EveryParameterHasAFlag(t *testing.T) {
	t.Parallel()
	tests := []struct {
		parameter string
		args      []string
		got       func(config) any
		want      any
	}{
		{"key size", []string{"-max-key-size", "2KiB"}, func(c config) any { return c.engine.MaxKeySize }, uint32(2 << 10)},
		{"value size", []string{"-max-value-size", "2MiB"}, func(c config) any { return c.engine.MaxValueSize }, uint32(2 << 20)},
		{"segment size", []string{"-max-segment-size", "1MiB"}, func(c config) any { return c.engine.MaxSegmentSize }, int64(1 << 20)},
		{"sync policy", []string{"-sync", "never"}, func(c config) any { return c.engine.Sync }, engine.SyncNever},
		{"sync interval", []string{"-sync-interval", "3s"}, func(c config) any { return c.engine.SyncInterval }, 3 * time.Second},
		{"TCP address", []string{"-addr", "127.0.0.1:7001"}, func(c config) any { return c.addr }, "127.0.0.1:7001"},
		{"connection limit", []string{"-max-conns", "7"}, func(c config) any { return c.server.MaxConns }, 7},
		{"idle timeout", []string{"-idle-timeout", "90s"}, func(c config) any { return c.server.IdleTimeout }, 90 * time.Second},
		{"compaction ratio", []string{"-compact-ratio", "0.25"}, func(c config) any { return c.engine.CompactRatio }, 0.25},
		{"compaction minimum", []string{"-compact-min-bytes", "1MiB"}, func(c config) any { return c.engine.CompactMinBytes }, int64(1 << 20)},
		{"compaction check period", []string{"-compact-interval", "1m"}, func(c config) any { return c.engine.CompactInterval }, time.Minute},
		{"step window budget", []string{"-compact-max-bytes", "1MiB"}, func(c config) any { return c.engine.CompactMaxBytes }, int64(1 << 20)},
	}
	for _, tt := range tests {
		t.Run(tt.parameter, func(t *testing.T) {
			t.Parallel()
			cfg, err := parseConfig(append([]string{"-dir", "/data"}, tt.args...), io.Discard)
			require.NoError(t, err)
			assert.Equal(t, tt.want, tt.got(cfg))
		})
	}
}

func TestParseConfig_Values(t *testing.T) {
	t.Parallel()
	cfg, err := parseConfig([]string{
		"-addr", "127.0.0.1:7000", "-dir", "/tmp/x", "-sync", "always",
		"-max-segment-size", "4KiB", "-max-key-size", "2KiB", "-max-value-size", "512B",
		"-compact-ratio", "1", "-compact-min-bytes", "1MiB", "-compact-max-bytes", "8KiB",
		"-compact-interval", "0", "-max-conns", "3", "-idle-timeout", "30s",
	}, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, engine.Options{
		MaxSegmentSize: 4 << 10, MaxKeySize: 2 << 10, MaxValueSize: 512,
		Sync: engine.SyncAlways, CompactRatio: 1, CompactMinBytes: 1 << 20, CompactMaxBytes: 8 << 10,
	}, cfg.engine, "no SyncInterval with -sync always; 0 disables the trigger")
	// The parser accepts every key the write policy allows.
	assert.Equal(t, int64(2<<10), cfg.server.Limits.MaxBulk)
	assert.Equal(t, 3, cfg.server.MaxConns)
	assert.Equal(t, 30*time.Second, cfg.server.IdleTimeout)

	cfg, err = parseConfig([]string{"-sync", "interval", "-sync-interval", "250ms"}, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, 250*time.Millisecond, cfg.engine.SyncInterval)
}

func TestByteSize(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   string
		want int64
		out  string
	}{
		{"4096", 4096, "4KiB"},
		{"512B", 512, "512B"},
		{"1KiB", 1 << 10, "1KiB"},
		{"64MiB", 64 << 20, "64MiB"},
		{"2GiB", 2 << 30, "2GiB"},
		{"1536KiB", 1536 << 10, "1536KiB"},
		{"0", 0, "0"},
	}
	for _, tt := range tests {
		var b byteSize
		require.NoError(t, b.Set(tt.in), tt.in)
		assert.Equal(t, tt.want, int64(b), tt.in)
		assert.Equal(t, tt.out, b.String(), tt.in)
	}
	for _, bad := range []string{"", "MiB", "1.5MiB", "-1KiB", "1 KiB", "1kib", "9999999999999GiB"} {
		var b byteSize
		assert.Error(t, b.Set(bad), bad)
	}
}

// client checks raw replies byte for byte.
type client struct {
	t  *testing.T
	c  net.Conn
	br *bufio.Reader
}

func dial(t *testing.T, addr string) *client {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	require.NoError(t, c.SetDeadline(time.Now().Add(guard)))
	t.Cleanup(func() {
		if err := c.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Errorf("close client: %v", err)
		}
	})
	return &client{t: t, c: c, br: bufio.NewReader(c)}
}

// do sends req and checks that the reply is exactly want.
func (c *client) do(req, want string) {
	c.t.Helper()
	_, err := io.WriteString(c.c, req)
	require.NoError(c.t, err)
	got := make([]byte, len(want))
	_, err = io.ReadFull(c.br, got)
	require.NoError(c.t, err, "reply to %q", req)
	require.Equal(c.t, want, string(got), "reply to %q", req)
}

// readBulk sends req and returns its bulk-string reply.
func (c *client) readBulk(req string) string {
	c.t.Helper()
	_, err := io.WriteString(c.c, req)
	require.NoError(c.t, err)
	header, err := c.br.ReadString('\n')
	require.NoError(c.t, err)
	require.True(c.t, strings.HasPrefix(header, "$"), "not a bulk reply: %q", header)
	n, err := strconv.Atoi(strings.TrimSpace(header[1:]))
	require.NoError(c.t, err)
	body := make([]byte, n+2)
	_, err = io.ReadFull(c.br, body)
	require.NoError(c.t, err)
	return string(body[:n])
}

// The whole stack over 127.0.0.1:0 with a real engine on SimFS: each
// command, a binary value, persistence across a reopen, and a second
// instance refused by the directory lock (DD 2.1, ARCHITECTURE §9).
func TestServe_EngineOnSimFS(t *testing.T) {
	t.Parallel()
	fsys := simfs.New()
	cfg, err := parseConfig([]string{"-dir", "/data", "-sync", "always", "-max-segment-size", "4KiB"}, io.Discard)
	require.NoError(t, err)
	log := slog.New(slog.DiscardHandler)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		served <- serve(ctx, fsys, cfg, func() (net.Listener, error) { return ln, nil }, log)
	}()

	cl := dial(t, ln.Addr().String())
	cl.do("PING\r\n", "+PONG\r\n")
	cl.do("SET k v1\r\n", "+OK\r\n")
	cl.do("SET k v2\r\n", "+OK\r\n")
	cl.do("GET k\r\n", "$2\r\nv2\r\n")
	cl.do("*3\r\n$3\r\nSET\r\n$3\r\nbin\r\n$5\r\na\x00\r\nb\r\n", "+OK\r\n")
	cl.do("*2\r\n$3\r\nGET\r\n$3\r\nbin\r\n", "$5\r\na\x00\r\nb\r\n")
	cl.do("SET gone x\r\n", "+OK\r\n")
	cl.do("DEL gone\r\n", ":1\r\n")
	cl.do("DEL gone\r\n", ":0\r\n")
	cl.do("GET gone\r\n", "$-1\r\n")
	cl.do("COMPACT\r\n", "+OK\r\n")
	info := cl.readBulk("INFO\r\n")
	assert.Contains(t, info, "keys:2\r\n")
	assert.Contains(t, info, "read_only:0\r\n")
	assert.Contains(t, info, "compactions:1\r\n")
	cl.do("CONFIG GET save\r\n", "-ERR unknown_command 'CONFIG'\r\n")

	// A second instance on the same directory fails on the lock, before
	// it listens.
	err = serve(context.Background(), fsys, cfg, func() (net.Listener, error) {
		t.Error("a locked instance must not listen")
		return nil, errors.New("unreachable")
	}, log)
	require.ErrorIs(t, err, engine.ErrLocked)

	cancel()
	require.NoError(t, <-served)

	eng, err := engine.Open(fsys, "/data", engine.Options{})
	require.NoError(t, err)
	got, err := eng.Get([]byte("k"))
	require.NoError(t, err)
	assert.Equal(t, "v2", string(got))
	got, err = eng.Get([]byte("bin"))
	require.NoError(t, err)
	assert.Equal(t, "a\x00\r\nb", string(got))
	_, err = eng.Get([]byte("gone"))
	require.ErrorIs(t, err, engine.ErrKeyNotFound)
	require.NoError(t, eng.Close())
}

// DD 2.3.3.4 through the whole stack: a SET whose disk write fails with an
// I/O error is rolled back and answered "io_error", never "corrupt" (no
// stored byte was checked), and the engine stays writable.
func TestServe_FailedWriteRepliesIOErrorNotCorrupt(t *testing.T) {
	t.Parallel()
	fsys := simfs.New()
	cfg, err := parseConfig([]string{"-dir", "/data", "-sync", "always"}, io.Discard)
	require.NoError(t, err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		served <- serve(ctx, fsys, cfg, func() (net.Listener, error) { return ln, nil }, slog.New(slog.DiscardHandler))
	}()

	cl := dial(t, ln.Addr().String())
	cl.do("SET a 1\r\n", "+OK\r\n")
	fsys.FailNth(simfs.OpWrite, 1, errors.New("input/output error"))
	cl.do("SET b 2\r\n", "-ERR io_error a disk operation failed, see the server log\r\n")
	cl.do("GET b\r\n", "$-1\r\n")
	cl.do("SET b 3\r\n", "+OK\r\n")
	cl.do("GET b\r\n", "$1\r\n3\r\n")

	cancel()
	require.NoError(t, <-served)
}

// A failing listen closes the engine again, so its lock is released.
func TestServe_ListenFailureReleasesEngine(t *testing.T) {
	t.Parallel()
	fsys := simfs.New()
	cfg, err := parseConfig([]string{"-dir", "/data"}, io.Discard)
	require.NoError(t, err)
	err = serve(context.Background(), fsys, cfg, func() (net.Listener, error) {
		return nil, assert.AnError
	}, slog.New(slog.DiscardHandler))
	require.ErrorIs(t, err, assert.AnError)

	eng, err := engine.Open(fsys, "/data", engine.Options{})
	require.NoError(t, err, "the lock must be free")
	require.NoError(t, eng.Close())
}

// runningBinary is run() on OSFS in a goroutine, as main would start it.
type runningBinary struct {
	addr   string
	stderr *strings.Builder
	cancel context.CancelFunc
	code   chan int
}

// startRun starts run with args and waits for its "listening" log line.
// The cancel func stands in for SIGINT/SIGTERM, which main turns into ctx's
// end with signal.NotifyContext.
func startRun(t *testing.T, args ...string) *runningBinary {
	t.Helper()
	pr, pw := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	rb := &runningBinary{stderr: &strings.Builder{}, cancel: cancel, code: make(chan int, 1)}
	go func() {
		code := run(ctx, args, io.Discard, pw)
		// Closing the pipe ends the reader below; it cannot fail.
		if err := pw.Close(); err != nil {
			t.Errorf("close pipe: %v", err)
		}
		rb.code <- code
	}()

	addr := make(chan string, 1)
	logDone := make(chan struct{})
	go func() {
		defer close(logDone)
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			line := sc.Text()
			rb.stderr.WriteString(line + "\n")
			if i := strings.Index(line, " addr="); i >= 0 && strings.Contains(line, "listening") {
				addr <- strings.Fields(line[i+len(" addr="):])[0]
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-logDone
	})
	select {
	case rb.addr = <-addr:
	case code := <-rb.code:
		<-logDone
		t.Fatalf("run exited with %d before listening: %s", code, rb.stderr.String())
	case <-time.After(guard):
		t.Fatal("run did not start listening")
	}
	return rb
}

// SIGINT/SIGTERM shut down gracefully with exit code 0, and the data is
// there for the next run; a second instance on the same directory fails
// with "locked" (ARCHITECTURE §9, §12).
func TestRun_GracefulShutdownOnOSFS(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "data")
	rb := startRun(t, "-addr", "127.0.0.1:0", "-dir", dir)
	cl := dial(t, rb.addr)
	cl.do("SET k v\r\n", "+OK\r\n")

	var stderr bytes.Buffer
	code := run(context.Background(), []string{"-addr", "127.0.0.1:0", "-dir", dir}, io.Discard, &stderr)
	assert.Equal(t, exitFailure, code)
	assert.Contains(t, stderr.String(), "locked")

	rb.cancel()
	assert.Equal(t, exitOK, <-rb.code)

	eng, err := engine.Open(vfs.OSFS{}, dir, engine.Options{})
	require.NoError(t, err)
	got, err := eng.Get([]byte("k"))
	require.NoError(t, err)
	assert.Equal(t, "v", string(got))
	require.NoError(t, eng.Close())
}
