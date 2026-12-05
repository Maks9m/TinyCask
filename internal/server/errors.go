package server

import (
	"errors"
	"fmt"
)

// ErrProtocol reports a request that breaks RESP framing or a parser limit.
// The server answers "-ERR protocol <detail>" and closes only that
// connection (DD 2.1, ARCHITECTURE §9).
var ErrProtocol = errors.New("server: protocol error")

// ErrServerClosed is returned by Serve once Shutdown has been called.
var ErrServerClosed = errors.New("server: closed")

// protocolError is an ErrProtocol whose detail goes into the reply.
type protocolError struct{ detail string }

func (e *protocolError) Error() string        { return ErrProtocol.Error() + ": " + e.detail }
func (e *protocolError) Is(target error) bool { return target == ErrProtocol }

// errProtocol returns an ErrProtocol with a formatted detail.
func errProtocol(format string, args ...any) error {
	return &protocolError{detail: fmt.Sprintf(format, args...)}
}

// protocolDetail returns the detail for the "-ERR protocol" reply.
func protocolDetail(err error) string {
	if pe, ok := errors.AsType[*protocolError](err); ok {
		return pe.detail
	}
	return "invalid request"
}
