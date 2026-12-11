package server

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// guard bounds every blocking step of a test, so a bug fails the test
// instead of hanging it. It never decides an outcome.
const guard = 10 * time.Second

// testServer is a Server on 127.0.0.1:0 with its Serve result.
type testServer struct {
	*Server
	addr     string
	serveErr chan error
}

// startServer serves store on a fresh local port. Cleanup shuts it down and
// checks that Serve returned ErrServerClosed and no connection is left.
func startServer(t *testing.T, store Store, opts Options) *testServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	return serveOn(t, store, opts, ln)
}

func serveOn(t *testing.T, store Store, opts Options, ln net.Listener) *testServer {
	t.Helper()
	if opts.Logger == nil {
		opts.Logger, _ = testLogger(t)
	}
	s, err := New(store, opts)
	require.NoError(t, err)
	ts := &testServer{Server: s, addr: ln.Addr().String(), serveErr: make(chan error, 1)}
	go func() { ts.serveErr <- s.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), guard)
		defer cancel()
		assert.NoError(t, s.Shutdown(ctx))
		assert.ErrorIs(t, <-ts.serveErr, ErrServerClosed)
		assert.Zero(t, s.openConns(), "connections left after Shutdown")
	})
	return ts
}

// client is a raw TCP client that checks replies byte for byte.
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

func (c *client) send(s string) {
	c.t.Helper()
	_, err := io.WriteString(c.c, s)
	require.NoError(c.t, err)
}

// expect reads exactly len(want) bytes and compares them.
func (c *client) expect(want string) {
	c.t.Helper()
	got := make([]byte, len(want))
	_, err := io.ReadFull(c.br, got)
	require.NoError(c.t, err, "waiting for %q", want)
	require.Equal(c.t, want, string(got))
}

// expectClosed checks that the server closed the connection.
func (c *client) expectClosed() {
	c.t.Helper()
	_, err := c.br.ReadByte()
	require.Error(c.t, err)
	var ne net.Error
	require.False(c.t, errors.As(err, &ne) && ne.Timeout(), "connection still open: %v", err)
}

func (c *client) close() {
	c.t.Helper()
	require.NoError(c.t, c.c.Close())
}

// ARCHITECTURE §9: 100 commands in one packet get 100 replies, in order.
func TestServer_Pipelining(t *testing.T) {
	t.Parallel()
	ts := startServer(t, newFakeStore(), Options{})
	cl := dial(t, ts.addr)

	var req, want strings.Builder
	for i := range 100 {
		// Each group of four commands works on one key.
		key := string(rune('a' + (i/4)%26))
		switch i % 4 {
		case 0:
			req.WriteString("SET " + key + " v" + key + "\r\n")
			want.WriteString("+OK\r\n")
		case 1:
			req.WriteString(encode(args("GET", key)))
			want.WriteString("$2\r\nv" + key + "\r\n")
		case 2:
			req.WriteString("PING\r\n")
			want.WriteString("+PONG\r\n")
		case 3:
			req.WriteString(encode(args("DEL", key)))
			want.WriteString(":1\r\n")
		}
	}
	cl.send(req.String())
	cl.expect(want.String())
}

// A protocol error is answered after the replies before it, and closes only
// that connection (DD 2.1, ARCHITECTURE §9).
func TestServer_ProtocolErrorClosesOnlyThatConnection(t *testing.T) {
	t.Parallel()
	ts := startServer(t, newFakeStore(), Options{})
	bad, good := dial(t, ts.addr), dial(t, ts.addr)
	good.send("PING\r\n")
	good.expect("+PONG\r\n")

	bad.send("PING\r\n*1\r\n$-5\r\n")
	bad.expect("+PONG\r\n-ERR protocol invalid bulk length\r\n")
	bad.expectClosed()

	good.send("PING\r\n")
	good.expect("+PONG\r\n")
}

// Unknown commands (CONFIG included) and wrong arity keep the connection
// open (ARCHITECTURE §9, DD 2.1.1 item 5); QUIT closes it.
func TestServer_ErrorsKeepConnectionQuitCloses(t *testing.T) {
	t.Parallel()
	ts := startServer(t, newFakeStore(), Options{})
	cl := dial(t, ts.addr)
	cl.send("CONFIG GET save\r\nGET\r\nPING\r\nQUIT\r\n")
	cl.expect("-ERR unknown_command 'CONFIG'\r\n" +
		"-ERR invalid_argument wrong number of arguments for 'get'\r\n" +
		"+PONG\r\n+OK\r\n")
	cl.expectClosed()
}

// Over MaxConns a new connection is closed at once, the open ones keep
// working, and a slot freed by a close is reused: accept never blocks.
func TestServer_MaxConns(t *testing.T) {
	t.Parallel()
	done := make(chan struct{}, 1)
	ts := startServer(t, newFakeStore(), Options{MaxConns: 1, onConnDone: func() { done <- struct{}{} }})

	first := dial(t, ts.addr)
	first.send("PING\r\n")
	first.expect("+PONG\r\n")

	extra := dial(t, ts.addr)
	extra.expectClosed()

	first.send("PING\r\n")
	first.expect("+PONG\r\n")
	first.close()
	<-done

	third := dial(t, ts.addr)
	third.send("PING\r\n")
	third.expect("+PONG\r\n")
}

// DD 2.1: a connection idle for IdleTimeout is closed.
func TestServer_IdleTimeout(t *testing.T) {
	t.Parallel()
	log, logBuf := testLogger(t)
	ts := startServer(t, newFakeStore(), Options{IdleTimeout: 50 * time.Millisecond, Logger: log})
	cl := dial(t, ts.addr)
	cl.send("PING\r\n")
	cl.expect("+PONG\r\n")
	cl.expectClosed()
	assert.Contains(t, logBuf.String(), "idle connection closed")
}

// DD 2.1, DD 2.8: the idle timeout counts from the last request, not from
// the connect. A client that sends requests back to back for twice
// IdleTimeout is never idle that long, so it is never closed. The timeout
// is long enough that a pause of the test process cannot reach it.
func TestServer_ActiveConnectionOutlivesIdleTimeout(t *testing.T) {
	t.Parallel()
	const idle = time.Second
	log, logBuf := testLogger(t)
	ts := startServer(t, newFakeStore(), Options{IdleTimeout: idle, Logger: log})
	cl := dial(t, ts.addr)
	start := time.Now()
	for time.Since(start) < 2*idle {
		cl.send("PING\r\n")
		cl.expect("+PONG\r\n")
	}
	assert.NotContains(t, logBuf.String(), "idle connection closed")
}

// pipeListener hands out the server ends of net.Pipe connections, whose
// writes block until the client reads: a client that never reads makes the
// server hit its write deadline deterministically.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

// dialPipe connects a client end to the listener.
func (l *pipeListener) dialPipe(t *testing.T) net.Conn {
	t.Helper()
	server, cl := net.Pipe()
	l.conns <- server
	t.Cleanup(func() { assert.NoError(t, cl.Close()) })
	return cl
}

// ARCHITECTURE §9: a client that stops reading is dropped at the write
// deadline instead of holding its goroutine forever.
func TestServer_WriteTimeout(t *testing.T) {
	t.Parallel()
	done := make(chan struct{}, 1)
	ln := newPipeListener()
	ts := serveOn(t, newFakeStore(), Options{WriteTimeout: 50 * time.Millisecond,
		onConnDone: func() { done <- struct{}{} }}, ln)
	cl := ln.dialPipe(t)
	_, err := io.WriteString(cl, "PING\r\n")
	require.NoError(t, err)

	select {
	case <-done:
	case <-time.After(guard):
		t.Fatal("connection not dropped at the write deadline")
	}
	assert.Zero(t, ts.openConns())
}

// Shutdown wakes idle connections, waits for their goroutines, and stops
// Serve (ARCHITECTURE §9).
func TestServer_ShutdownClosesIdleConnections(t *testing.T) {
	t.Parallel()
	ts := startServer(t, newFakeStore(), Options{})
	clients := make([]*client, 5)
	for i := range clients {
		clients[i] = dial(t, ts.addr)
		clients[i].send("PING\r\n")
		clients[i].expect("+PONG\r\n")
	}

	require.NoError(t, ts.Shutdown(context.Background()))
	require.ErrorIs(t, <-ts.serveErr, ErrServerClosed)
	ts.serveErr <- ErrServerClosed // for the cleanup check
	assert.Zero(t, ts.openConns())
	for _, cl := range clients {
		cl.expectClosed()
	}
	require.NoError(t, ts.Shutdown(context.Background()), "a second Shutdown is a no-op")
}

// A command running when Shutdown starts finishes and its reply is sent
// before the connection closes (ARCHITECTURE §9).
func TestServer_ShutdownWaitsForRunningCommand(t *testing.T) {
	t.Parallel()
	store := newFakeStore()
	store.entered = make(chan string, 1)
	store.blockPut = make(chan struct{})
	ts := startServer(t, store, Options{})
	cl := dial(t, ts.addr)
	cl.send("SET k v\r\nGET k\r\n")
	require.Equal(t, "put", <-store.entered)

	shutdown := make(chan error, 1)
	go func() { shutdown <- ts.Shutdown(context.Background()) }()
	// Serve returns once the listener is closed: Shutdown is under way.
	require.ErrorIs(t, <-ts.serveErr, ErrServerClosed)
	ts.serveErr <- ErrServerClosed
	select {
	case err := <-shutdown:
		t.Fatalf("Shutdown returned %v while a command was running", err)
	default:
	}

	close(store.blockPut)
	cl.expect("+OK\r\n")
	// The pipelined GET is not started: the server is going away.
	cl.expectClosed()
	require.NoError(t, <-shutdown)
	assert.Zero(t, ts.openConns())
}

// When Shutdown's ctx ends first, running commands are canceled and every
// goroutine is still waited for before Shutdown returns.
func TestServer_ShutdownDeadlineCancelsCommands(t *testing.T) {
	t.Parallel()
	store := newFakeStore()
	store.entered = make(chan string, 1)
	store.compactWaitsForCtx = true
	log, logBuf := testLogger(t)
	ts := startServer(t, store, Options{Logger: log})
	cl := dial(t, ts.addr)
	cl.send("COMPACT\r\n")
	require.Equal(t, "compact", <-store.entered)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := ts.Shutdown(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, ts.openConns(), "Shutdown returned before its goroutines ended")
	assert.Contains(t, logBuf.String(), "unexpected store error")
	cl.expectClosed()
}

func TestServer_ServeAfterShutdownOrTwice(t *testing.T) {
	t.Parallel()
	ts := startServer(t, newFakeStore(), Options{})
	// A served PING proves the first Serve has registered.
	cl := dial(t, ts.addr)
	cl.send("PING\r\n")
	cl.expect("+PONG\r\n")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.Error(t, ts.Serve(ln), "second Serve")
	require.NoError(t, ln.Close())

	s, err := New(newFakeStore(), Options{})
	require.NoError(t, err)
	require.NoError(t, s.Shutdown(context.Background()))
	ln, err = net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.ErrorIs(t, s.Serve(ln), ErrServerClosed)
	_, err = net.Dial("tcp", ln.Addr().String())
	require.Error(t, err, "Serve after Shutdown must close the listener")
}

// flakyListener fails Accept a few times, then behaves like inner.
type flakyListener struct {
	net.Listener
	// mu guards fails.
	mu    sync.Mutex
	fails int
}

func (l *flakyListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	if l.fails > 0 {
		l.fails--
		l.mu.Unlock()
		return nil, errors.New("accept: too many open files")
	}
	l.mu.Unlock()
	return l.Listener.Accept()
}

// A failing Accept is retried with a backoff, not fatal.
func TestServer_AcceptErrorsAreRetried(t *testing.T) {
	t.Parallel()
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	log, logBuf := testLogger(t)
	ts := serveOn(t, newFakeStore(), Options{Logger: log}, &flakyListener{Listener: inner, fails: 3})
	cl := dial(t, ts.addr)
	cl.send("PING\r\n")
	cl.expect("+PONG\r\n")
	assert.Equal(t, 3, strings.Count(logBuf.String(), "accept failed"))
}

// A listener closed by someone else ends Serve with an error, not a spin.
func TestServer_ListenerClosedElsewhere(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s, err := New(newFakeStore(), Options{})
	require.NoError(t, err)
	serveErr := make(chan error, 1)
	go func() { serveErr <- s.Serve(ln) }()
	require.NoError(t, ln.Close())
	err = <-serveErr
	require.ErrorIs(t, err, net.ErrClosed)
	require.NotErrorIs(t, err, ErrServerClosed)
	require.NoError(t, s.Shutdown(context.Background()))
}

func TestNew_Options(t *testing.T) {
	t.Parallel()
	s, err := New(newFakeStore(), Options{})
	require.NoError(t, err)
	assert.Equal(t, DefaultMaxConns, s.opts.MaxConns)
	assert.Equal(t, DefaultIdleTimeout, s.opts.IdleTimeout)
	assert.Equal(t, DefaultWriteTimeout, s.opts.WriteTimeout)
	assert.Equal(t, DefaultLimits(), s.opts.Limits)

	for _, bad := range []Options{
		{MaxConns: -1}, {IdleTimeout: -1}, {WriteTimeout: -1}, {Limits: Limits{MaxArgs: -1}},
	} {
		_, err := New(newFakeStore(), bad)
		assert.Error(t, err, "%+v", bad)
	}
}
