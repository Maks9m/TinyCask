package engine

import (
	"context"
	"log/slog"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// The automatic compaction trigger (DD 2.5 "Умова запуску", DD 2.8;
// ARCHITECTURE §5.5 "Trigger", §12). The buildCompactable fixture has a garbage ratio
// of about 0.38, so these ratios sit on either side of it.
const (
	ratioBelowFixture = 0.5
	ratioAboveFixture = 0.3
)

// logRecorder is a slog.Handler that keeps every message, safe for the
// background goroutines that log.
type logRecorder struct {
	mu   sync.Mutex
	msgs []string
}

func newLogRecorder() *logRecorder { return &logRecorder{} }

func (r *logRecorder) logger() *slog.Logger { return slog.New(r) }

func (r *logRecorder) Enabled(context.Context, slog.Level) bool { return true }

func (r *logRecorder) Handle(_ context.Context, rec slog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, rec.Message)
	return nil
}

func (r *logRecorder) WithAttrs([]slog.Attr) slog.Handler { return r }

func (r *logRecorder) WithGroup(string) slog.Handler { return r }

// has reports whether msg was logged.
func (r *logRecorder) has(msg string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, m := range r.msgs {
		if m == msg {
			return true
		}
	}
	return false
}

const msgAutoCompactFailed = "engine: automatic compaction failed, will retry at a later check"

// compactTicker drives the trigger by hand: every check reports on done.
type compactTicker struct {
	ticks   chan time.Time
	done    chan struct{}
	started atomic.Int32
	stopped atomic.Bool
}

func newCompactTicker() *compactTicker {
	return &compactTicker{ticks: make(chan time.Time), done: make(chan struct{})}
}

// install makes opts use this ticker with the given thresholds.
func (c *compactTicker) install(opts *Options, ratio float64, minBytes int64) {
	opts.CompactInterval = time.Hour // never fires by itself: the channel is ours
	opts.CompactRatio = ratio
	opts.CompactMinBytes = minBytes
	opts.newCompactTicker = func(d time.Duration) (<-chan time.Time, func()) {
		c.started.Add(1)
		return c.ticks, func() { c.stopped.Store(true) }
	}
	opts.hooks.afterCompactCheck = func() { c.done <- struct{}{} }
}

// tick delivers one tick and returns once the check, and any merge it
// started, has finished.
func (c *compactTicker) tick() {
	c.ticks <- time.Time{}
	<-c.done
}

// autoCompactSetup builds the garbage fixture and opens it with a hand
// driven trigger.
func autoCompactSetup(t *testing.T, ratio float64, minBytes int64) (*Engine, *simfs.SimFS, *history, *compactTicker, *logRecorder, Options) {
	t.Helper()
	fsys := simfs.New()
	opts := testOptions(limits{})
	h := buildCompactable(t, fsys, opts)
	ticker := newCompactTicker()
	ticker.install(&opts, ratio, minBytes)
	logs := newLogRecorder()
	opts.Logger = logs.logger()
	e, err := Open(fsys, testDir, opts)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	require.Equal(t, int32(1), ticker.started.Load(), "the trigger started once")
	return e, fsys, h, ticker, logs, opts
}

// TestAutoCompact_NoMergeBelowThreshold: neither a low garbage ratio nor a
// small store starts a merge, and the directory is not touched.
func TestAutoCompact_NoMergeBelowThreshold(t *testing.T) {
	cases := []struct {
		name     string
		ratio    float64
		minBytes int64
	}{
		{"garbage ratio below CompactRatio", ratioBelowFixture, 1},
		{"disk below CompactMinBytes", ratioAboveFixture, 1 << 30},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, fsys, h, ticker, _, _ := autoCompactSetup(t, c.ratio, c.minBytes)
			before := snapshot(t, fsys, testDir)
			ticker.tick()
			ticker.tick()
			assert.Zero(t, e.Stats().Compactions)
			assert.Equal(t, before, snapshot(t, fsys, testDir))
			h.check(t, e)
		})
	}
}

// TestAutoCompact_MergesAboveThreshold: one tick over both thresholds runs
// steps (DD 2.5, "Умова запуску"): here one, whose window is every sealed
// file, since that reclaims the most (DD 2.5.8). A step does not roll, so
// the active segment stays and the output's ID is above it. The next tick
// sees no garbage and does nothing.
func TestAutoCompact_MergesAboveThreshold(t *testing.T) {
	e, fsys, h, ticker, _, opts := autoCompactSetup(t, ratioAboveFixture, 1)
	active := activeID(t, e)
	ticker.tick()
	assert.Equal(t, uint64(1), e.Stats().Compactions)
	out := compact(firstSegmentID, active-1, active+1)
	require.Equal(t, []string{out.String(), storage.SegmentName(active)}, dataFiles(t, fsys, testDir))
	require.Equal(t, []string{out.WithKind(storage.KindHint).String()}, hintFiles(t, fsys, testDir))
	assert.Zero(t, e.Stats().GarbageRatio)
	h.check(t, e)

	ticker.tick()
	assert.Equal(t, uint64(1), e.Stats().Compactions, "no garbage, no second merge")

	require.NoError(t, e.Close())
	assert.True(t, ticker.stopped.Load(), "Close stopped the ticker")
	opts.CompactInterval = 0
	e = reopen(t, fsys, fsys, testDir, opts)
	h.check(t, e)
}

// TestAutoCompact_DisabledByZeroInterval: CompactInterval 0 starts no
// ticker at all, whatever the garbage.
func TestAutoCompact_DisabledByZeroInterval(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	buildCompactable(t, fsys, opts)
	opts.CompactRatio, opts.CompactMinBytes = ratioAboveFixture, 1
	opts.newCompactTicker = func(time.Duration) (<-chan time.Time, func()) {
		t.Error("the trigger must not start")
		return nil, func() {}
	}
	e := openTest(t, fsys, opts)
	assert.Zero(t, e.Stats().Compactions)
}

// pauseFirstCopy makes the first merge's afterCopy hook signal entered and
// wait for release; later merges pass through.
func pauseFirstCopy(opts *Options) (entered, release chan struct{}) {
	entered, release = make(chan struct{}), make(chan struct{})
	var once atomic.Bool
	opts.hooks.afterCopy = func() {
		if once.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	}
	return entered, release
}

// TestAutoCompact_NoOverlap (DD 2.5, "не більше одного злиття"): a tick
// during a Compact call starts no second merge, and a Compact call during
// a triggered merge gets ErrCompactionRunning.
func TestAutoCompact_NoOverlap(t *testing.T) {
	t.Run("tick during Compact", func(t *testing.T) {
		fsys := simfs.New()
		opts := testOptions(limits{})
		h := buildCompactable(t, fsys, opts)
		ticker := newCompactTicker()
		ticker.install(&opts, ratioAboveFixture, 1)
		entered, release := pauseFirstCopy(&opts)
		logs := newLogRecorder()
		opts.Logger = logs.logger()
		e := openTest(t, fsys, opts)

		manual := make(chan error, 1)
		go func() { manual <- e.Compact(context.Background()) }()
		<-entered
		ticker.tick() // returns once the check has given up
		assert.False(t, logs.has(msgAutoCompactFailed), "a running merge is not a failure")
		close(release)
		require.NoError(t, <-manual)
		assert.Equal(t, uint64(1), e.Stats().Compactions, "exactly one merge ran")
		h.check(t, e)
	})
	t.Run("Compact during a triggered merge", func(t *testing.T) {
		fsys := simfs.New()
		opts := testOptions(limits{})
		h := buildCompactable(t, fsys, opts)
		ticker := newCompactTicker()
		ticker.install(&opts, ratioAboveFixture, 1)
		entered, release := pauseFirstCopy(&opts)
		e := openTest(t, fsys, opts)

		ticker.ticks <- time.Time{}
		<-entered
		requireOnlyEngineError(t, e.Compact(context.Background()), ErrCompactionRunning)
		close(release)
		<-ticker.done
		assert.Equal(t, uint64(1), e.Stats().Compactions)
		h.check(t, e)
	})
}

// TestAutoCompact_FailedMergeIsRetried (DD 2.5.7): a merge that fails on a
// write is logged, leaves the engine writable with no .tmp, and the next
// check merges successfully.
func TestAutoCompact_FailedMergeIsRetried(t *testing.T) {
	e, fsys, h, ticker, logs, _ := autoCompactSetup(t, ratioAboveFixture, 1)
	fsys.FailNth(simfs.OpWrite, 3, nil)
	ticker.tick()
	assert.False(t, fsys.Disarm(simfs.OpWrite), "the fault fired")
	assert.True(t, logs.has(msgAutoCompactFailed))
	assert.False(t, e.Stats().ReadOnly, "only a failed sync makes the engine read-only")
	assert.Zero(t, e.Stats().Compactions)
	for _, name := range mustList(t, fsys, testDir) {
		assert.False(t, strings.HasSuffix(name, ".tmp"), "left %s", name)
	}
	h.check(t, e)

	ticker.tick()
	assert.Equal(t, uint64(1), e.Stats().Compactions, "retried at the next check")
	h.check(t, e)
}

// TestAutoCompact_FailedSyncMakesReadOnly (DD 2.5.7, DD 2.7.3): a step
// whose output fsync fails leaves the engine read-only; later checks do not
// touch the disk.
func TestAutoCompact_FailedSyncMakesReadOnly(t *testing.T) {
	e, fsys, h, ticker, logs, _ := autoCompactSetup(t, ratioAboveFixture, 1)
	// A step does not roll: sync 1 is the active segment's before the
	// commit (DD 2.5.3), sync 2 the output's.
	fsys.FailNth(simfs.OpSync, 2, nil)
	ticker.tick()
	assert.False(t, fsys.Disarm(simfs.OpSync), "the fault fired")
	assert.True(t, logs.has(msgAutoCompactFailed))
	assert.True(t, e.Stats().ReadOnly)
	checkReadOnlyOwner(t, e)
	h.check(t, e)

	mark := len(fsys.Log())
	ticker.tick()
	assert.Equal(t, mark, len(fsys.Log()), "a read-only engine is not merged again")
	assert.Zero(t, e.Stats().Compactions)
}

// TestAutoCompact_CloseWaitsForTrigger (ARCHITECTURE §5.7, §6): Close
// cancels the trigger and does not return while its merge is running; the
// merge then ends cleanly (aborted or finished), with no .tmp left, and a
// reopen yields the model.
func TestAutoCompact_CloseWaitsForTrigger(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	h := buildCompactable(t, fsys, opts)
	ticker := newCompactTicker()
	ticker.install(&opts, ratioAboveFixture, 1)
	entered, release := pauseFirstCopy(&opts)
	opts.hooks.afterCompactCheck = func() {} // Close must not wait for a reader of done
	e, err := Open(fsys, testDir, opts)
	require.NoError(t, err)

	ticker.ticks <- time.Time{}
	<-entered
	closed := make(chan error, 1)
	go func() { closed <- e.Close() }()
	select {
	case err := <-closed:
		t.Fatalf("Close returned (%v) while the triggered merge was running", err)
	default:
	}
	close(release)
	require.NoError(t, <-closed)
	assert.True(t, ticker.stopped.Load(), "the ticker was stopped")
	for _, name := range mustList(t, fsys, testDir) {
		assert.False(t, strings.HasSuffix(name, ".tmp"), "left %s", name)
	}

	opts.CompactInterval = 0
	e = reopen(t, fsys, fsys, testDir, opts)
	h.check(t, e)
}

// TestOpen_RejectsBadAutoCompactOptions: impossible trigger settings fail
// before the directory is touched.
func TestOpen_RejectsBadAutoCompactOptions(t *testing.T) {
	// want is in the message, so an unrelated Open failure cannot pass.
	cases := map[string]struct {
		opts Options
		want string
	}{
		"negative ratio":     {Options{CompactRatio: -0.1}, "CompactRatio -0.1 is outside [0, 1]"},
		"ratio above 1":      {Options{CompactRatio: 1.5}, "CompactRatio 1.5 is outside [0, 1]"},
		"NaN ratio":          {Options{CompactRatio: math.NaN()}, "CompactRatio NaN is outside [0, 1]"},
		"negative min bytes": {Options{CompactMinBytes: -1}, "CompactMinBytes -1 is negative"},
		"negative max bytes": {Options{CompactMaxBytes: -1}, "CompactMaxBytes -1 is negative"},
		"negative interval":  {Options{CompactInterval: -time.Second}, "CompactInterval -1s is negative"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fsys := simfs.New()
			_, err := Open(fsys, testDir, tc.opts)
			require.ErrorContains(t, err, tc.want)
			assert.Empty(t, snapshot(t, fsys, testDir), "nothing was created")
		})
	}
}

// TestOpen_AcceptsRatioOne (DD 2.8): CompactRatio may be exactly 1, the
// top of [0, 1].
func TestOpen_AcceptsRatioOne(t *testing.T) {
	opts := testOptions(limits{})
	opts.CompactRatio = 1
	e := openTest(t, simfs.New(), opts)
	assert.InDelta(t, 1.0, e.opts.CompactRatio, 0)
}

// TestAutoCompact_DueAtExactThresholds (DD 2.5, DD 2.8): the trigger holds
// when the data files are exactly CompactMinBytes and the garbage ratio is
// exactly CompactRatio, and not one byte below either.
func TestAutoCompact_DueAtExactThresholds(t *testing.T) {
	opts := testOptions(limits{})
	opts.CompactMinBytes, opts.CompactRatio = 100, 0.5
	e := openTest(t, simfs.New(), opts)
	cases := []struct {
		live, disk int64
		due        bool
	}{
		{50, 100, true},  // both thresholds exactly
		{49, 99, false},  // one byte below CompactMinBytes
		{51, 100, false}, // garbage just below the ratio
	}
	for _, c := range cases {
		e.liveBytes.Store(c.live)
		e.diskBytes.Store(c.disk)
		assert.Equal(t, c.due, e.compactDue(), "live %d, disk %d", c.live, c.disk)
	}
	// Put the counters back, so Close and the checks see the real files.
	e.liveBytes.Store(0)
	e.diskBytes.Store(0)
}

// TestAutoCompact_Defaults: zero fields get the DD 2.8 defaults, and the
// trigger stays off.
func TestAutoCompact_Defaults(t *testing.T) {
	opts, err := Options{}.withDefaults()
	require.NoError(t, err)
	assert.InDelta(t, DefaultCompactRatio, opts.CompactRatio, 0)
	assert.Equal(t, DefaultCompactMinBytes, opts.CompactMinBytes)
	assert.Equal(t, int64(256<<20), opts.CompactMaxBytes, "step window budget: 256 MiB (DD 2.8)")
	assert.Zero(t, opts.CompactInterval, "the trigger is opt-in")
	assert.Equal(t, 10*time.Second, DefaultCompactInterval)
}

// compactSucceedFailSucceed opens the buildCompactable fixture and runs a
// merge that completes, one whose .tmp cannot be written, and one more that
// completes. It returns the engine, still open, and the history.
func compactSucceedFailSucceed(t *testing.T, fsys *simfs.SimFS, opts Options) (*Engine, *history) {
	t.Helper()
	h := buildCompactable(t, fsys, opts)
	e, err := Open(fsys, testDir, opts)
	require.NoError(t, err)
	require.Zero(t, e.Stats().Compactions)

	ops := loggedBy(fsys, func() { require.NoError(t, e.Compact(context.Background())) })
	op, n := ordinal(t, ops, call{entry: "write compact_*"}) // the first write of the .tmp
	fsys.FailNth(op, n, nil)
	require.Error(t, e.Compact(context.Background()))
	require.NoError(t, e.Compact(context.Background()))
	return e, h
}

// Stats counts the merges that completed in this run; a failed one does
// not count, and Close keeps the final value.
func TestStats_CompactionsCountsCompletedMerges(t *testing.T) {
	fsys := simfs.New()
	e, _ := compactSucceedFailSucceed(t, fsys, testOptions(limits{}))
	assert.Equal(t, uint64(2), e.Stats().Compactions)
	require.NoError(t, e.Close())
	assert.Equal(t, uint64(2), e.Stats().Compactions, "final value after Close")
}

// The count is of this run: a reopen starts from zero.
func TestStats_CompactionsStartAtZeroAfterReopen(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	e, h := compactSucceedFailSucceed(t, fsys, opts)
	require.NoError(t, e.Close())
	e = reopen(t, fsys, fsys, testDir, opts)
	assert.Zero(t, e.Stats().Compactions)
	h.check(t, e)
}

// DD 2.4.2: a merge that crashes with its .tmp written but not renamed
// leaves the .tmp on disk, and recovery removes it.
func TestCrash_RecoveryRemovesTmpOfInterruptedMerge(t *testing.T) {
	fsys := simfs.New()
	opts := testOptions(limits{})
	h := buildCompactable(t, fsys, opts)
	e, err := Open(fsys, testDir, opts)
	require.NoError(t, err)
	fsys.OnNext(simfs.OpRename, func(string) { fsys.Crash() }) // the .tmp's rename
	require.Error(t, e.Compact(context.Background()))
	require.Error(t, e.Close(), "every handle died in the crash")
	fsys.Restart(simfs.KeepAll)

	isTmp := func(k storage.FileKind) bool { return k == storage.KindCompactTmp }
	require.NotEmpty(t, filesOfKind(t, fsys, testDir, isTmp), "the crash left the .tmp")
	e = reopen(t, fsys, fsys, testDir, opts)
	h.check(t, e)
	assert.Empty(t, filesOfKind(t, fsys, testDir, isTmp), "recovery removed the .tmp")
}
