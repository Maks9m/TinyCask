package server

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/engine"
)

// step is one request and the exact reply bytes it must get.
type step struct {
	req, reply string
	close      bool // the connection must close after this reply
}

// runSteps sends each request through the parser and the dispatcher, as a
// connection would, and compares the replies byte for byte.
func runSteps(t *testing.T, store Store, steps []step) {
	t.Helper()
	log, _ := testLogger(t)
	d := newDispatcher(store, log)
	for _, s := range steps {
		req, err := ReadRequest(bufio.NewReader(strings.NewReader(s.req)), DefaultLimits())
		require.NoError(t, err, "request %q", s.req)
		var out bytes.Buffer
		w := NewWriter(&out, 64)
		closeConn := d.exec(context.Background(), w, req)
		require.NoError(t, w.Flush())
		assert.Equal(t, s.reply, out.String(), "reply to %q", s.req)
		assert.Equal(t, s.close, closeConn, "close after %q", s.req)
	}
}

// The replies DD 2.1.1 says match Redis, byte for byte.
func TestDispatch_SameAsRedis(t *testing.T) {
	t.Parallel()
	runSteps(t, newFakeStore(), []step{
		{req: "GET missing\r\n", reply: "$-1\r\n"},
		{req: "SET k v\r\n", reply: "+OK\r\n"},
		{req: "GET k\r\n", reply: "$1\r\nv\r\n"},
		{req: "DEL k\r\n", reply: ":1\r\n"},
		{req: "DEL k\r\n", reply: ":0\r\n"},
		{req: "PING\r\n", reply: "+PONG\r\n"},
		{req: "PING msg\r\n", reply: "$3\r\nmsg\r\n"},
		{req: "QUIT\r\n", reply: "+OK\r\n", close: true},
		{req: "QUIT now\r\n", reply: "+OK\r\n", close: true},
	})
}

// Each difference listed in DD 2.1.1 has its own case.
func TestDispatch_DifferencesFromRedis(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		steps []step
	}{
		{"1: empty key rejected", []step{
			{req: "*3\r\n$3\r\nSET\r\n$0\r\n\r\n$1\r\nv\r\n", reply: "-ERR invalid_argument empty key\r\n"},
		}},
		{"2: DEL takes exactly one key", []step{
			{req: "SET a 1\r\n", reply: "+OK\r\n"},
			{req: "DEL a b\r\n", reply: "-ERR invalid_argument wrong number of arguments for 'del'\r\n"},
			{req: "GET a\r\n", reply: "$1\r\n1\r\n"},
		}},
		{"3: inline quotes are not parsed", []step{
			{req: "SET \"a b\" c\r\n", reply: "-ERR invalid_argument wrong number of arguments for 'set'\r\n"},
			{req: "SET \"a\" c\r\n", reply: "+OK\r\n"},
			{req: "*2\r\n$3\r\nGET\r\n$3\r\n\"a\"\r\n", reply: "$1\r\nc\r\n"},
		}},
		{"4: PUT and DELETE are aliases", []step{
			{req: "PUT k v\r\n", reply: "+OK\r\n"},
			{req: "GET k\r\n", reply: "$1\r\nv\r\n"},
			{req: "DELETE k\r\n", reply: ":1\r\n"},
			{req: "DELETE k\r\n", reply: ":0\r\n"},
		}},
		{"5: CONFIG and other Redis commands are unknown", []step{
			{req: "CONFIG GET save\r\n", reply: "-ERR unknown_command 'CONFIG'\r\n"},
			{req: "MSET a 1 b 2\r\n", reply: "-ERR unknown_command 'MSET'\r\n"},
			{req: "PING\r\n", reply: "+PONG\r\n"},
		}},
		{"6: COMPACT and the INFO format", []step{
			{req: "SET k v\r\n", reply: "+OK\r\n"},
			{req: "COMPACT\r\n", reply: "+OK\r\n"},
			{req: "INFO\r\n", reply: bulk("keys:1\r\nsegments:1\r\ndisk_bytes:4\r\nlive_bytes:2\r\n" +
				"garbage_ratio:0.5000\r\nread_only:0\r\ncompactions:1\r\n")},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runSteps(t, newFakeStore(), tt.steps)
		})
	}
}

func bulk(s string) string { return fmt.Sprintf("$%d\r\n%s\r\n", len(s), s) }

// statsStore is a fakeStore whose Stats returns st.
type statsStore struct {
	*fakeStore
	st engine.Stats
}

func (s statsStore) Stats() engine.Stats { return s.st }

// DD 2.8.4: each INFO line prints its own Stats field. Every field has a
// different value, so a line that prints another field (segments from
// DataFiles, say) shows.
func TestDispatch_InfoReportsEachField(t *testing.T) {
	t.Parallel()
	st := engine.Stats{
		Keys: 1, Segments: 2, DataFiles: 3, DiskBytes: 40, LiveBytes: 5,
		GarbageRatio: 0.875, ReadOnly: true, Compactions: 6,
	}
	runSteps(t, statsStore{newFakeStore(), st}, []step{
		{req: "INFO\r\n", reply: bulk("keys:1\r\nsegments:2\r\ndisk_bytes:40\r\nlive_bytes:5\r\n" +
			"garbage_ratio:0.8750\r\nread_only:1\r\ncompactions:6\r\n")},
	})
}

// DD 2.1: command names are case-insensitive, ASCII only.
func TestDispatch_CaseInsensitive(t *testing.T) {
	t.Parallel()
	runSteps(t, newFakeStore(), []step{
		{req: "set k v\r\n", reply: "+OK\r\n"},
		{req: "Get k\r\n", reply: "$1\r\nv\r\n"},
		{req: "pInG\r\n", reply: "+PONG\r\n"},
		{req: "put k w\r\n", reply: "+OK\r\n"},
		{req: "delete k\r\n", reply: ":1\r\n"},
		{req: "info\r\n", reply: bulk("keys:0\r\nsegments:1\r\ndisk_bytes:0\r\nlive_bytes:0\r\n" +
			"garbage_ratio:0.5000\r\nread_only:0\r\ncompactions:0\r\n")},
		{req: "compact\r\n", reply: "+OK\r\n"},
		{req: "quit\r\n", reply: "+OK\r\n", close: true},
		// U+017F folds to 'S' under Unicode rules; it must not become SET.
		{req: "ſET k v\r\n", reply: "-ERR unknown_command '??ET'\r\n"},
	})
}

// A long unknown name is cut before quoting, so the reply stays one short,
// well-formed line.
func TestDispatch_LongUnknownName(t *testing.T) {
	t.Parallel()
	name := strings.Repeat("X", 500)
	runSteps(t, newFakeStore(), []step{
		{req: name + "\r\n", reply: "-ERR unknown_command '" + strings.Repeat("X", maxQuotedName) + "'\r\n"},
	})
}

// The parser's default bulk limit is the engine's default value limit
// (DD 2.8); resp.go cannot import the engine, so this test ties them.
func TestDefaultMaxBulkMatchesEngine(t *testing.T) {
	t.Parallel()
	assert.EqualValues(t, engine.DefaultMaxValueSize, DefaultMaxBulk)
}

// Wrong arity is answered and keeps the connection open (ARCHITECTURE §9).
func TestDispatch_WrongArity(t *testing.T) {
	t.Parallel()
	reqs := map[string]string{
		"PING a b":  "ping",
		"SET k":     "set",
		"SET k v x": "set",
		"PUT k":     "put",
		"GET":       "get",
		"GET a b":   "get",
		"DEL":       "del",
		"DELETE":    "delete",
		"COMPACT x": "compact",
		"INFO all":  "info",
	}
	for req, name := range reqs {
		runSteps(t, newFakeStore(), []step{{
			req:   req + "\r\n",
			reply: "-ERR invalid_argument wrong number of arguments for '" + name + "'\r\n",
		}})
	}
}

// One function maps engine errors to codes; read-only wins over any cause
// it wraps (DD 2.3.3.3), and an unknown error is "internal" plus a log line.
// An I/O error is "io_error", never "corrupt" (DD 2.3.3.4), and its cause
// goes to the log only.
func TestDispatch_EngineErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		err   error
		reply string
	}{
		{engine.ErrNoSpace, "-ERR no_space no space left on device\r\n"},
		{fmt.Errorf("%w: %w", engine.ErrReadOnly, engine.ErrNoSpace), "-ERR read_only the store refuses writes\r\n"},
		{fmt.Errorf("%w: %w", engine.ErrReadOnly, engine.ErrCorrupt), "-ERR read_only the store refuses writes\r\n"},
		{fmt.Errorf("%w: %w", engine.ErrReadOnly, engine.ErrIO), "-ERR read_only the store refuses writes\r\n"},
		{fmt.Errorf("%w: write secret /data/seg: input/output error", engine.ErrIO),
			"-ERR io_error a disk operation failed, see the server log\r\n"},
		{engine.ErrInvalidKey, "-ERR invalid_argument empty key\r\n"},
		{engine.ErrKeyTooLarge, "-ERR invalid_argument key too large\r\n"},
		{engine.ErrValueTooLarge, "-ERR invalid_argument value too large\r\n"},
		{fmt.Errorf("engine: crc: %w", engine.ErrCorrupt), "-ERR corrupt stored data failed validation\r\n"},
		{engine.ErrCompactionRunning, "-ERR busy a compaction is already running\r\n"},
		{engine.ErrClosed, "-ERR internal see the server log\r\n"},
		{errors.New("secret /path detail"), "-ERR internal see the server log\r\n"},
	}
	for _, tt := range tests {
		t.Run(tt.err.Error(), func(t *testing.T) {
			t.Parallel()
			store := newFakeStore()
			store.setErr(tt.err)
			log, logBuf := testLogger(t)
			d := newDispatcher(store, log)
			for _, req := range []string{"SET k v", "GET k", "DEL k", "COMPACT"} {
				var out bytes.Buffer
				w := NewWriter(&out, 64)
				d.exec(context.Background(), w, args(strings.Fields(req)...))
				require.NoError(t, w.Flush())
				assert.Equal(t, tt.reply, out.String(), req)
			}
			code, _, known := errorReply(tt.err)
			assert.Equal(t, !known, strings.Contains(logBuf.String(), "unexpected store error"))
			assert.Equal(t, code == codeIO, strings.Contains(logBuf.String(), "store I/O error"))
			assert.NotContains(t, tt.reply, "secret", "details must stay in the log")
		})
	}
}
