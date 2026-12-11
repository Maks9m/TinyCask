package server

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"strconv"
	"strings"

	"github.com/Maks9m/TinyCask/internal/engine"
)

// Store is what the server needs from the engine; *engine.Engine satisfies
// it. The server imports engine only for its error sentinels and Stats
// (ARCHITECTURE §2, R-SRV).
type Store interface {
	Put(key, value []byte) error
	Get(key []byte) ([]byte, error)
	Delete(key []byte) error
	Compact(ctx context.Context) error
	Stats() engine.Stats
}

// Reply codes of "-ERR <code> <detail>" (ARCHITECTURE §9).
const (
	codeNoSpace         = "no_space"
	codeReadOnly        = "read_only"
	codeIO              = "io_error"
	codeInvalidArgument = "invalid_argument"
	codeCorrupt         = "corrupt"
	codeBusy            = "busy"
	codeUnknownCommand  = "unknown_command"
	codeInternal        = "internal"
	codeProtocol        = "protocol"
)

// maxQuotedName is how much of an unknown command name the reply quotes.
const maxQuotedName = 64

// command is one row of the dispatch table. Arity counts the command name.
type command struct {
	minArgs, maxArgs int
	// run writes the reply; it returns true if the connection must close.
	run func(d *dispatcher, ctx context.Context, w *Writer, args [][]byte) bool
}

// commandTable is DD 2.1's command set, keyed by upper-case name; PUT and
// DELETE are TinyCask's own aliases (DD 2.1.1 item 4). A function, not a
// var, to avoid package-level mutable state.
func commandTable() map[string]command {
	set := command{3, 3, (*dispatcher).set}
	del := command{2, 2, (*dispatcher).del}
	return map[string]command{
		"PING":    {1, 2, (*dispatcher).ping},
		"SET":     set,
		"PUT":     set,
		"GET":     {2, 2, (*dispatcher).get},
		"DEL":     del,
		"DELETE":  del,
		"COMPACT": {1, 1, (*dispatcher).compact},
		"INFO":    {1, 1, (*dispatcher).info},
		// Like Redis, QUIT ignores any arguments.
		"QUIT": {1, math.MaxInt, (*dispatcher).quit},
	}
}

// dispatcher runs commands against the store.
type dispatcher struct {
	store    Store
	log      *slog.Logger
	commands map[string]command
}

func newDispatcher(store Store, log *slog.Logger) *dispatcher {
	return &dispatcher{store: store, log: log, commands: commandTable()}
}

// exec runs one request (at least one argument) and writes its reply. It
// returns true if the connection must close. Unknown commands and wrong
// arity are answered and keep the connection open (ARCHITECTURE §9).
func (d *dispatcher) exec(ctx context.Context, w *Writer, args [][]byte) bool {
	name := upperASCII(args[0])
	cmd, ok := d.commands[name]
	if !ok {
		// DD 2.1.1 item 5: CONFIG and every other Redis command land here.
		// The name is cut before quoting so the closing quote survives.
		quoted := args[0][:min(len(args[0]), maxQuotedName)]
		w.Error(codeUnknownCommand, "'"+string(quoted)+"'")
		return false
	}
	if len(args) < cmd.minArgs || len(args) > cmd.maxArgs {
		w.Error(codeInvalidArgument, "wrong number of arguments for '"+strings.ToLower(name)+"'")
		return false
	}
	return cmd.run(d, ctx, w, args)
}

// upperASCII upper-cases ASCII letters only, so no Unicode case folding can
// turn another word into a command name.
func upperASCII(b []byte) string {
	out := []byte(string(b))
	for i, c := range out {
		if 'a' <= c && c <= 'z' {
			out[i] = c - ('a' - 'A')
		}
	}
	return string(out)
}

func (d *dispatcher) ping(_ context.Context, w *Writer, args [][]byte) bool {
	if len(args) == 1 {
		w.Simple("PONG")
	} else {
		w.Bulk(args[1])
	}
	return false
}

func (d *dispatcher) set(_ context.Context, w *Writer, args [][]byte) bool {
	if err := d.store.Put(args[1], args[2]); err != nil {
		d.replyError(w, "set", err)
		return false
	}
	w.Simple("OK")
	return false
}

func (d *dispatcher) get(_ context.Context, w *Writer, args [][]byte) bool {
	value, err := d.store.Get(args[1])
	switch {
	case errors.Is(err, engine.ErrKeyNotFound):
		w.Null()
	case err != nil:
		d.replyError(w, "get", err)
	default:
		w.Bulk(value)
	}
	return false
}

func (d *dispatcher) del(_ context.Context, w *Writer, args [][]byte) bool {
	err := d.store.Delete(args[1])
	switch {
	case err == nil:
		w.Int(1)
	case errors.Is(err, engine.ErrKeyNotFound):
		w.Int(0)
	default:
		d.replyError(w, "del", err)
	}
	return false
}

func (d *dispatcher) compact(ctx context.Context, w *Writer, _ [][]byte) bool {
	if err := d.store.Compact(ctx); err != nil {
		d.replyError(w, "compact", err)
		return false
	}
	w.Simple("OK")
	return false
}

// info writes the name:value lines of DD 2.8.4, in that order.
func (d *dispatcher) info(_ context.Context, w *Writer, _ [][]byte) bool {
	st := d.store.Stats()
	readOnly := 0
	if st.ReadOnly {
		readOnly = 1
	}
	const garbageDigits = 4
	lines := []struct{ name, value string }{
		{"keys", strconv.Itoa(st.Keys)},
		{"segments", strconv.Itoa(st.Segments)},
		{"disk_bytes", strconv.FormatInt(st.DiskBytes, 10)},
		{"live_bytes", strconv.FormatInt(st.LiveBytes, 10)},
		{"garbage_ratio", strconv.FormatFloat(st.GarbageRatio, 'f', garbageDigits, 64)},
		{"read_only", strconv.Itoa(readOnly)},
		{"compactions", strconv.FormatUint(st.Compactions, 10)},
	}
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l.name)
		b.WriteByte(':')
		b.WriteString(l.value)
		b.WriteString("\r\n")
	}
	w.Bulk([]byte(b.String()))
	return false
}

func (d *dispatcher) quit(_ context.Context, w *Writer, _ [][]byte) bool {
	w.Simple("OK")
	return true
}

// replyError answers an engine error with its code. An error the table does
// not know becomes "internal"; its details, like those of an I/O error, go
// to the log, never to the client (ARCHITECTURE §9).
func (d *dispatcher) replyError(w *Writer, op string, err error) {
	code, detail, ok := errorReply(err)
	switch {
	case !ok:
		d.log.Error("server: unexpected store error", "command", op, "err", err)
	case code == codeIO:
		d.log.Error("server: store I/O error", "command", op, "err", err)
	}
	w.Error(code, detail)
}

// errorReply is the one mapping from engine errors to reply codes
// (ARCHITECTURE §9). Rows are checked in order: read-only comes first
// because it may wrap any cause (DD 2.3.3.3). ok is false for an error no
// row names.
func errorReply(err error) (code, detail string, ok bool) {
	rows := []struct {
		err          error
		code, detail string
	}{
		{engine.ErrReadOnly, codeReadOnly, "the store refuses writes"},
		{engine.ErrNoSpace, codeNoSpace, "no space left on device"},
		// DD 2.3.3.4: a failed system call, not damaged data. The cause
		// (file, errno) is logged by replyError.
		{engine.ErrIO, codeIO, "a disk operation failed, see the server log"},
		{engine.ErrInvalidKey, codeInvalidArgument, "empty key"},
		{engine.ErrKeyTooLarge, codeInvalidArgument, "key too large"},
		{engine.ErrValueTooLarge, codeInvalidArgument, "value too large"},
		{engine.ErrCompactionRunning, codeBusy, "a compaction is already running"},
		{engine.ErrCorrupt, codeCorrupt, "stored data failed validation"},
	}
	for _, r := range rows {
		if errors.Is(err, r.err) {
			return r.code, r.detail, true
		}
	}
	return codeInternal, "see the server log", false
}
