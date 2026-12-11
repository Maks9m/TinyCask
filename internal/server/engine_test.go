package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/engine"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// ARCHITECTURE §9: a real engine that is already closed behind the server.
// No reply row names ErrClosed (main stops the server before it closes the
// engine), so every store command is answered "internal" and logged, and
// the connection stays open for commands that need no store.
func TestServer_ClosedEngine(t *testing.T) {
	t.Parallel()
	eng, err := engine.Open(simfs.New(), "/data", engine.Options{})
	require.NoError(t, err)
	require.NoError(t, eng.Put([]byte("k"), []byte("v")))
	require.NoError(t, eng.Close())
	log, logBuf := testLogger(t)
	ts := startServer(t, eng, Options{Logger: log})
	cl := dial(t, ts.addr)

	const internal = "-ERR internal see the server log\r\n"
	cl.send("SET k w\r\n")
	cl.expect(internal)
	cl.send("GET k\r\n")
	cl.expect(internal)
	cl.send("DEL k\r\n")
	cl.expect(internal)
	cl.send("COMPACT\r\n")
	cl.expect(internal)
	cl.send("PING\r\n")
	cl.expect("+PONG\r\n")
	assert.Contains(t, logBuf.String(), "engine: closed")
}
