package server

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"time"
)

// connBufSize is the read and write buffer of one connection.
const connBufSize = 16 << 10

// serveConn runs requests from c until it closes, breaks the protocol, sends
// QUIT, idles out or the server shuts down. The caller closes c.
func (s *Server) serveConn(ctx context.Context, c net.Conn) {
	br := bufio.NewReaderSize(c, connBufSize)
	w := NewWriter(c, connBufSize)
	for {
		// Pipelining: replies are flushed only when no complete input is
		// left, so a pipeline is answered in one write (ARCHITECTURE §9).
		if br.Buffered() == 0 && !s.flush(c, w) {
			return
		}
		// The deadline is set before closing is checked, so a Shutdown
		// that expires it cannot be overwritten unseen.
		if err := c.SetReadDeadline(time.Now().Add(s.opts.IdleTimeout)); err != nil {
			return
		}
		if s.closing.Load() {
			s.flush(c, w)
			return
		}
		req, err := ReadRequest(br, s.opts.Limits)
		if err != nil {
			s.endConn(c, w, err)
			return
		}
		// Set before the command: a large reply may flush while it is
		// written.
		if err := c.SetWriteDeadline(time.Now().Add(s.opts.WriteTimeout)); err != nil {
			return
		}
		if s.d.exec(ctx, w, req) {
			s.flush(c, w)
			return
		}
	}
}

// flush sends the buffered replies under a fresh write deadline and reports
// whether the connection is still usable.
func (s *Server) flush(c net.Conn, w *Writer) bool {
	if err := c.SetWriteDeadline(time.Now().Add(s.opts.WriteTimeout)); err != nil {
		return false
	}
	if err := w.Flush(); err != nil {
		s.opts.Logger.Debug("server: write failed", "remote", c.RemoteAddr().String(), "err", err)
		return false
	}
	return true
}

// endConn handles the error that stopped reading. A protocol error is
// answered before the connection closes (DD 2.1); the replies to the
// requests before it are sent first, in order.
func (s *Server) endConn(c net.Conn, w *Writer, err error) {
	remote := c.RemoteAddr().String()
	switch {
	case errors.Is(err, ErrProtocol):
		w.Error(codeProtocol, protocolDetail(err))
		s.flush(c, w)
		s.opts.Logger.Debug("server: protocol error", "remote", remote, "err", err)
	case errors.Is(err, io.EOF):
		s.flush(c, w)
	case s.closing.Load():
		// Woken by Shutdown: send what is buffered and go.
		s.flush(c, w)
	case isTimeout(err):
		s.opts.Logger.Debug("server: idle connection closed", "remote", remote)
	default:
		s.opts.Logger.Debug("server: read failed", "remote", remote, "err", err)
	}
}

func isTimeout(err error) bool {
	ne, ok := errors.AsType[net.Error](err)
	return ok && ne.Timeout()
}
