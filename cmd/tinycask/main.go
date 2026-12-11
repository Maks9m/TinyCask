// Command tinycask runs the TinyCask key-value server: it parses the flags of
// ARCHITECTURE §12, opens the engine on the data directory, serves the RESP2
// subset of DD 2.1, and shuts down gracefully on SIGINT or SIGTERM.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Maks9m/TinyCask/internal/engine"
	"github.com/Maks9m/TinyCask/internal/server"
	"github.com/Maks9m/TinyCask/internal/vfs"
)

const version = "v0.1.0"

const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

// shutdownGrace is how long in-flight commands may run after a signal
// (ARCHITECTURE §9).
const shutdownGrace = 5 * time.Second

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run executes the command until ctx ends (a signal) and returns the exit
// code, so it is testable without os.Exit.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	cfg, err := parseConfig(args, stderr)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return exitOK
	case err != nil:
		return exitUsage
	}
	if cfg.showVersion {
		if _, err := fmt.Fprintln(stdout, versionString()); err != nil {
			return exitFailure
		}
		return exitOK
	}

	log := slog.New(slog.NewTextHandler(stderr, nil))
	cfg.engine.Logger = log
	cfg.server.Logger = log
	listen := func() (net.Listener, error) { return net.Listen("tcp", cfg.addr) }
	if err := serve(ctx, vfs.OSFS{}, cfg, listen, log); err != nil {
		if errors.Is(err, engine.ErrLocked) {
			log.Error("tinycask: data directory is locked by another process", "dir", cfg.dir)
		} else {
			log.Error("tinycask: stopped with an error", "err", err)
		}
		return exitFailure
	}
	return exitOK
}

// serve opens the engine, serves until ctx ends, then stops the server
// before closing the engine (ARCHITECTURE §9). The engine is opened before
// listening, so a locked directory fails before the port is taken.
func serve(ctx context.Context, fsys vfs.FS, cfg config, listen func() (net.Listener, error), log *slog.Logger) error {
	eng, err := engine.Open(fsys, cfg.dir, cfg.engine)
	if err != nil {
		return fmt.Errorf("open %s: %w", cfg.dir, err)
	}
	srv, err := server.New(eng, cfg.server)
	if err != nil {
		return errors.Join(err, eng.Close())
	}
	ln, err := listen()
	if err != nil {
		return errors.Join(fmt.Errorf("listen: %w", err), eng.Close())
	}
	log.Info("tinycask: listening", "addr", ln.Addr().String(), "dir", cfg.dir)

	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	// Serve never returns nil, so a nil serveErr means it is still running.
	var serveErr error
	select {
	case <-ctx.Done():
		log.Info("tinycask: shutting down")
	case serveErr = <-served:
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	shutdownErr := srv.Shutdown(shutdownCtx)
	if serveErr == nil {
		serveErr = <-served
	}
	if errors.Is(serveErr, server.ErrServerClosed) {
		serveErr = nil
	}
	closeErr := eng.Close()
	if closeErr != nil {
		closeErr = fmt.Errorf("close engine: %w", closeErr)
	}
	return errors.Join(serveErr, shutdownErr, closeErr)
}

// config is the parsed command line.
type config struct {
	addr, dir   string
	engine      engine.Options
	server      server.Options
	showVersion bool
}

// flagValues holds the raw flag values of ARCHITECTURE §12 before checking.
type flagValues struct {
	addr, dir, sync                                     string
	syncInterval, compactInterval, idleTimeout          time.Duration
	segmentSize, keySize, valueSize, minBytes, maxBytes byteSize
	compactRatio                                        float64
	maxConns                                            int
	showVersion                                         bool
}

// parseConfig parses and checks args. Every invalid or contradictory value
// is a usage error, reported before the data directory is touched
// (ARCHITECTURE §12). It returns flag.ErrHelp for -h.
func parseConfig(args []string, stderr io.Writer) (config, error) {
	fs := flag.NewFlagSet("tinycask", flag.ContinueOnError)
	fs.SetOutput(stderr)
	v := flagValues{
		segmentSize: byteSize(engine.DefaultMaxSegmentSize),
		keySize:     byteSize(engine.DefaultMaxKeySize),
		valueSize:   byteSize(engine.DefaultMaxValueSize),
		minBytes:    byteSize(engine.DefaultCompactMinBytes),
		maxBytes:    byteSize(engine.DefaultCompactMaxBytes),
	}
	fs.StringVar(&v.addr, "addr", ":6380", "listen address")
	fs.StringVar(&v.dir, "dir", "./data", "data directory")
	fs.StringVar(&v.sync, "sync", engine.SyncInterval.String(), "fsync policy: always | interval | never")
	fs.DurationVar(&v.syncInterval, "sync-interval", engine.DefaultSyncInterval,
		"fsync period; valid only with -sync interval")
	fs.Var(&v.segmentSize, "max-segment-size", "roll threshold (B, KiB, MiB, GiB)")
	fs.Var(&v.keySize, "max-key-size", "largest key a SET accepts")
	fs.Var(&v.valueSize, "max-value-size", "largest value a SET accepts")
	fs.Float64Var(&v.compactRatio, "compact-ratio", engine.DefaultCompactRatio,
		"garbage ratio that triggers a merge, in (0, 1]")
	fs.Var(&v.minBytes, "compact-min-bytes", "no automatic merge below this disk size")
	fs.Var(&v.maxBytes, "compact-max-bytes",
		"budget of a merge step's window; a window of one file may exceed it")
	fs.DurationVar(&v.compactInterval, "compact-interval", engine.DefaultCompactInterval,
		"how often the merge trigger is checked; 0 disables it")
	fs.IntVar(&v.maxConns, "max-conns", server.DefaultMaxConns, "connection limit")
	fs.DurationVar(&v.idleTimeout, "idle-timeout", server.DefaultIdleTimeout,
		"close a connection that sends nothing for this long")
	fs.BoolVar(&v.showVersion, "version", false, "print the version and exit")

	if err := fs.Parse(args); err != nil {
		return config{}, err
	}
	explicit := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	cfg, err := v.check(fs.Args(), explicit["sync-interval"])
	if err != nil {
		if _, werr := fmt.Fprintf(stderr, "tinycask: %v\n", err); werr != nil {
			return config{}, errors.Join(err, werr)
		}
		fs.Usage()
		return config{}, err
	}
	return cfg, nil
}

// check turns the flag values into a config, rejecting what the engine or
// server would reject later, and contradictions (DD 2.8.3).
func (v flagValues) check(rest []string, syncIntervalSet bool) (config, error) {
	if len(rest) > 0 {
		return config{}, fmt.Errorf("unexpected argument %q", rest[0])
	}
	policy, ok := map[string]engine.SyncPolicy{
		"always": engine.SyncAlways, "interval": engine.SyncInterval, "never": engine.SyncNever,
	}[v.sync]
	switch {
	case !ok:
		return config{}, fmt.Errorf("-sync %q is not always, interval or never", v.sync)
	case syncIntervalSet && policy != engine.SyncInterval:
		return config{}, fmt.Errorf("-sync-interval is valid only with -sync interval, not %s (DD 2.8.3)", v.sync)
	case v.syncInterval <= 0:
		return config{}, fmt.Errorf("-sync-interval %v must be positive", v.syncInterval)
	case v.segmentSize <= 0:
		return config{}, errors.New("-max-segment-size must be positive")
	case v.keySize <= 0 || v.keySize > math.MaxUint32:
		return config{}, fmt.Errorf("-max-key-size must be in [1 B, %d B]", uint32(math.MaxUint32))
	case v.valueSize <= 0 || v.valueSize > math.MaxUint32:
		return config{}, fmt.Errorf("-max-value-size must be in [1 B, %d B]", uint32(math.MaxUint32))
	case !(v.compactRatio > 0 && v.compactRatio <= 1): // written so that NaN fails too
		return config{}, fmt.Errorf("-compact-ratio %v must be in (0, 1]", v.compactRatio)
	case v.minBytes <= 0:
		return config{}, errors.New("-compact-min-bytes must be positive")
	case v.maxBytes <= 0:
		return config{}, errors.New("-compact-max-bytes must be positive")
	case v.compactInterval < 0:
		return config{}, fmt.Errorf("-compact-interval %v must not be negative", v.compactInterval)
	case v.maxConns < 1:
		return config{}, fmt.Errorf("-max-conns %d must be at least 1", v.maxConns)
	case v.idleTimeout <= 0:
		return config{}, fmt.Errorf("-idle-timeout %v must be positive", v.idleTimeout)
	case v.dir == "":
		return config{}, errors.New("-dir must not be empty")
	}
	if _, _, err := net.SplitHostPort(v.addr); err != nil {
		return config{}, fmt.Errorf("-addr %q: %w", v.addr, err)
	}
	opts := engine.Options{
		MaxSegmentSize:  int64(v.segmentSize),
		MaxKeySize:      uint32(v.keySize),
		MaxValueSize:    uint32(v.valueSize),
		Sync:            policy,
		CompactRatio:    v.compactRatio,
		CompactMinBytes: int64(v.minBytes),
		CompactMaxBytes: int64(v.maxBytes),
		CompactInterval: v.compactInterval,
	}
	if policy == engine.SyncInterval {
		opts.SyncInterval = v.syncInterval
	}
	lim := server.DefaultLimits()
	// No argument the write policy allows may be refused by the parser: a
	// key may be longer than the value limit.
	lim.MaxBulk = int64(max(v.keySize, v.valueSize))
	return config{
		addr:        v.addr,
		dir:         v.dir,
		engine:      opts,
		server:      server.Options{Limits: lim, MaxConns: v.maxConns, IdleTimeout: v.idleTimeout},
		showVersion: v.showVersion,
	}, nil
}

// byteSize is a flag value in bytes, written as a number with an optional
// unit: B, KiB, MiB or GiB.
type byteSize int64

func byteUnits() []struct {
	suffix string
	size   int64
} {
	return []struct {
		suffix string
		size   int64
	}{{"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}, {"B", 1}}
}

// String prints the size in the largest unit that divides it exactly.
func (b *byteSize) String() string {
	n := int64(*b)
	for _, u := range byteUnits() {
		if n != 0 && n%u.size == 0 {
			return strconv.FormatInt(n/u.size, 10) + u.suffix
		}
	}
	return strconv.FormatInt(n, 10)
}

// Set parses a size such as "64MiB", "512B" or "4096".
func (b *byteSize) Set(s string) error {
	num, unit := s, int64(1)
	for _, u := range byteUnits() {
		if rest, ok := strings.CutSuffix(s, u.suffix); ok {
			num, unit = rest, u.size
			break
		}
	}
	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil || n < 0 {
		return fmt.Errorf("invalid size %q: want a number with an optional B, KiB, MiB or GiB", s)
	}
	if n > math.MaxInt64/unit {
		return fmt.Errorf("size %q overflows", s)
	}
	*b = byteSize(n * unit)
	return nil
}

// versionString returns "tinycask <version>", plus the git revision if known.
func versionString() string {
	s := "tinycask " + version
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return s
	}
	var rev, dirty string
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			rev = setting.Value
		case "vcs.modified":
			if setting.Value == "true" {
				dirty = "-dirty"
			}
		}
	}
	const shortRevLen = 12
	if len(rev) > shortRevLen {
		rev = rev[:shortRevLen]
	}
	if rev != "" {
		s += " (" + rev + dirty + ")"
	}
	return s
}
