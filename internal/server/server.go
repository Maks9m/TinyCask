package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Server defaults (DD 2.1, DD 2.8, ARCHITECTURE §9).
const (
	// DefaultMaxConns is the connection limit.
	DefaultMaxConns = 1024
	// DefaultIdleTimeout closes a connection that sends nothing for this long.
	DefaultIdleTimeout = 5 * time.Minute
	// DefaultWriteTimeout bounds one flush of replies to a client.
	DefaultWriteTimeout = 10 * time.Second
)

// Accept retry delays: a failing Accept (such as "too many open files") is
// retried with a doubling delay instead of spinning or giving up.
const (
	acceptBackoffMin = 5 * time.Millisecond
	acceptBackoffMax = time.Second
)

// Options configures a Server. Zero fields take the defaults.
type Options struct {
	// Limits are the parser limits (ARCHITECTURE §9).
	Limits Limits
	// MaxConns is the most open connections; extra ones are closed at once.
	MaxConns int
	// IdleTimeout is the read deadline while waiting for a request.
	IdleTimeout time.Duration
	// WriteTimeout is the write deadline for replies.
	WriteTimeout time.Duration
	// Logger gets connection events and unexpected store errors (default:
	// discard).
	Logger *slog.Logger

	// onConnDone runs when a connection's goroutine has cleaned up; tests
	// wait on it instead of sleeping.
	onConnDone func()
	// onWoken runs once Shutdown has woken every open connection; tests
	// wait on it to act after that step instead of racing it.
	onWoken func()
}

// withDefaults fills zero fields and rejects negative ones.
func (o Options) withDefaults() (Options, error) {
	if o.MaxConns < 0 || o.IdleTimeout < 0 || o.WriteTimeout < 0 {
		return o, fmt.Errorf("server: negative option: MaxConns %d, IdleTimeout %v, WriteTimeout %v",
			o.MaxConns, o.IdleTimeout, o.WriteTimeout)
	}
	lim, err := o.Limits.withDefaults()
	if err != nil {
		return o, err
	}
	o.Limits = lim
	if o.MaxConns == 0 {
		o.MaxConns = DefaultMaxConns
	}
	if o.IdleTimeout == 0 {
		o.IdleTimeout = DefaultIdleTimeout
	}
	if o.WriteTimeout == 0 {
		o.WriteTimeout = DefaultWriteTimeout
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.onConnDone == nil {
		o.onConnDone = func() {}
	}
	if o.onWoken == nil {
		o.onWoken = func() {}
	}
	return o, nil
}

// Server is the TCP front end: one goroutine per connection, each owned by
// the Server, which waits for all of them in Shutdown (ARCHITECTURE §6).
type Server struct {
	opts Options
	d    *dispatcher
	// conns tracks connection goroutines; Shutdown waits for it.
	conns sync.WaitGroup
	// closing is set once by Shutdown; connections read it between
	// requests.
	closing atomic.Bool
	// done is closed by Shutdown; it wakes Serve from an accept backoff.
	done chan struct{}

	// mu guards the fields below.
	mu       sync.Mutex
	listener net.Listener
	open     map[net.Conn]struct{}
	// cancel ends the context of running commands (a COMPACT), when
	// Shutdown gives up waiting.
	cancel context.CancelFunc
}

// New returns a Server that runs commands against store.
func New(store Store, opts Options) (*Server, error) {
	opts, err := opts.withDefaults()
	if err != nil {
		return nil, err
	}
	return &Server{
		opts: opts,
		d:    newDispatcher(store, opts.Logger),
		done: make(chan struct{}),
		open: make(map[net.Conn]struct{}),
	}, nil
}

// Serve accepts connections on ln until Shutdown, then returns
// ErrServerClosed. It may be called once. Connections over MaxConns are
// closed at once, so accepting never blocks (ARCHITECTURE §9).
func (s *Server) Serve(ln net.Listener) error {
	ctx, err := s.register(ln)
	if err != nil {
		return err
	}
	delay := time.Duration(0)
	for {
		c, err := ln.Accept()
		if err != nil {
			if s.closing.Load() {
				return ErrServerClosed
			}
			if errors.Is(err, net.ErrClosed) {
				return fmt.Errorf("server: accept: %w", err)
			}
			delay = min(max(2*delay, acceptBackoffMin), acceptBackoffMax)
			s.opts.Logger.Warn("server: accept failed; retrying", "err", err, "delay", delay)
			if !s.wait(delay) {
				return ErrServerClosed
			}
			continue
		}
		delay = 0
		s.admit(ctx, c)
	}
}

// register records ln and creates the context of the commands it serves.
func (s *Server) register(ln net.Listener) (context.Context, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing.Load() {
		// A failed close is reported as itself, not hidden behind
		// ErrServerClosed, which callers treat as a normal end.
		if err := ln.Close(); err != nil {
			return nil, fmt.Errorf("server: close listener: %w", err)
		}
		return nil, ErrServerClosed
	}
	if s.listener != nil {
		return nil, errors.New("server: Serve called twice")
	}
	s.listener = ln
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	return ctx, nil
}

// wait sleeps for d unless Shutdown starts first; it reports whether to go on.
func (s *Server) wait(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-s.done:
		return false
	}
}

// admit starts a goroutine for c, or closes c if the server is full or
// shutting down.
func (s *Server) admit(ctx context.Context, c net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing.Load() || len(s.open) >= s.opts.MaxConns {
		s.opts.Logger.Warn("server: connection refused", "remote", c.RemoteAddr().String(),
			"open", len(s.open), "max_conns", s.opts.MaxConns, "shutting_down", s.closing.Load())
		s.closeConn(c)
		return
	}
	s.open[c] = struct{}{}
	s.conns.Go(func() {
		defer s.opts.onConnDone()
		defer s.forget(c)
		s.serveConn(ctx, c)
	})
}

// forget drops c from the open set and closes it.
func (s *Server) forget(c net.Conn) {
	s.mu.Lock()
	delete(s.open, c)
	s.mu.Unlock()
	s.closeConn(c)
}

// closeConn closes c. A client connection has nothing to lose on close, so
// a failure is only logged.
func (s *Server) closeConn(c net.Conn) {
	if err := c.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		s.opts.Logger.Debug("server: close connection", "remote", c.RemoteAddr().String(), "err", err)
	}
}

// Shutdown stops accepting, lets each connection finish the command it is
// running and send its replies, and waits for every connection goroutine
// (ARCHITECTURE §9). Idle connections are woken by an expired read
// deadline. If ctx ends first, running commands are canceled and every
// connection is closed; Shutdown still waits for the goroutines, then
// returns ctx's error. Later calls return at once.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	if s.closing.Swap(true) {
		s.mu.Unlock()
		return nil
	}
	close(s.done)
	ln := s.listener
	conns := slices.Collect(maps.Keys(s.open))
	s.mu.Unlock()

	var lnErr error
	if ln != nil {
		if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			lnErr = fmt.Errorf("server: close listener: %w", err)
		}
	}
	for _, c := range conns {
		// A connection blocked in a read wakes now; one running a command
		// sees closing when it is done.
		if err := c.SetReadDeadline(time.Unix(1, 0)); err != nil {
			s.closeConn(c)
		}
	}
	s.opts.onWoken()

	drained := make(chan struct{})
	go func() {
		s.conns.Wait()
		close(drained)
	}()
	select {
	case <-drained:
		s.cancelCommands()
		return lnErr
	case <-ctx.Done():
	}
	s.cancelCommands()
	s.mu.Lock()
	conns = slices.Collect(maps.Keys(s.open))
	s.mu.Unlock()
	for _, c := range conns {
		s.closeConn(c)
	}
	<-drained
	return errors.Join(lnErr, fmt.Errorf("server: shutdown: %w", ctx.Err()))
}

func (s *Server) cancelCommands() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
}

// openConns returns the number of open connections.
func (s *Server) openConns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.open)
}
