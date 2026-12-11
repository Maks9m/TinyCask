package main

import (
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// End to end through the real binary: go build, flags, signals and exit
// codes (DD 2.8.6, ARCHITECTURE §9, §12), which run() in-process cannot show.

// buildBinary runs go build on this package into a temporary directory.
func buildBinary(t *testing.T) string {
	t.Helper()
	goBin, err := exec.LookPath("go")
	require.NoError(t, err, "the end-to-end tests need the go tool on the PATH")
	bin := filepath.Join(t.TempDir(), "tinycask")
	out, err := exec.Command(goBin, "build", "-o", bin, ".").CombinedOutput()
	require.NoError(t, err, "go build: %s", out)
	return bin
}

// process is a started tinycask binary.
type process struct {
	cmd    *exec.Cmd
	stderr *readyWriter
	done   chan struct{} // closed once Wait has returned waitErr
	// waitErr is written before done is closed and read only after.
	waitErr error
}

// startBinary starts bin with args and waits for its "listening" log line.
func startBinary(t *testing.T, bin string, args ...string) *process {
	t.Helper()
	p := &process{
		cmd:    exec.Command(bin, args...),
		stderr: &readyWriter{marker: "tinycask: listening", ready: make(chan struct{})},
		done:   make(chan struct{}),
	}
	p.cmd.Stderr = p.stderr
	require.NoError(t, p.cmd.Start())
	go func() {
		p.waitErr = p.cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default: // still running after a failed check
			assert.NoError(t, p.cmd.Process.Kill())
			<-p.done
		}
	})
	select {
	case <-p.stderr.ready:
	case <-p.done:
		t.Fatalf("tinycask exited before listening (%v): %s", p.waitErr, p.stderr.text())
	case <-time.After(guard):
		t.Fatalf("tinycask did not start listening: %s", p.stderr.text())
	}
	return p
}

// addr reads the listening address from the "listening" log line.
func (p *process) addr(t *testing.T) string {
	t.Helper()
	for line := range strings.Lines(p.stderr.text()) {
		if _, rest, ok := strings.Cut(line, "tinycask: listening"); ok {
			if _, a, ok := strings.Cut(rest, " addr="); ok {
				return strings.Fields(a)[0]
			}
		}
	}
	t.Fatalf("no address in the log: %s", p.stderr.text())
	return ""
}

// stop sends sig and returns the exit code.
func (p *process) stop(t *testing.T, sig syscall.Signal) int {
	t.Helper()
	require.NoError(t, p.cmd.Process.Signal(sig))
	select {
	case <-p.done:
		return exitCode(t, p.waitErr)
	case <-time.After(guard):
		t.Fatalf("tinycask did not exit after %v: %s", sig, p.stderr.text())
		return -1
	}
}

// exitCode turns the error of Wait or Run into the process's exit code.
func exitCode(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return exitOK
	}
	exitErr, ok := errors.AsType[*exec.ExitError](err)
	require.True(t, ok, "not an exit status: %v", err)
	return exitErr.ExitCode()
}

// The binary serves SET and GET with -compact-max-bytes set, exits 0 on
// SIGTERM and on SIGINT, and the data is there for the next start.
func TestBinary_ServesAndStopsOnSignal(t *testing.T) {
	t.Parallel()
	bin := buildBinary(t)
	dir := filepath.Join(t.TempDir(), "data")
	args := []string{"-addr", "127.0.0.1:0", "-dir", dir, "-compact-max-bytes", "1MiB", "-idle-timeout", "1m"}

	first := startBinary(t, bin, args...)
	cl := dial(t, first.addr(t))
	cl.do("SET k v\r\n", "+OK\r\n")
	cl.do("GET k\r\n", "$1\r\nv\r\n")
	assert.Equal(t, exitOK, first.stop(t, syscall.SIGTERM), first.stderr.text())

	second := startBinary(t, bin, args...)
	dial(t, second.addr(t)).do("GET k\r\n", "$1\r\nv\r\n")
	assert.Equal(t, exitOK, second.stop(t, syscall.SIGINT), second.stderr.text())
}

// DD 2.8.6: an unknown flag or an invalid value exits with code 2 and a
// usage message, before the data directory is created.
func TestBinary_BadFlagExitsWithUsageCode(t *testing.T) {
	t.Parallel()
	bin := buildBinary(t)
	for _, args := range [][]string{
		{"-no-such-flag"},
		{"-compact-max-bytes", "0"},
		{"-idle-timeout", "-1s"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "data")
			cmd := exec.Command(bin, append(args, "-dir", dir)...)
			out, err := cmd.CombinedOutput()
			assert.Equal(t, exitUsage, exitCode(t, err), "%s", out)
			assert.Contains(t, string(out), "Usage of tinycask")
			assert.NoDirExists(t, dir)
		})
	}
}
