package engine

import (
	"fmt"
	"log/slog"
	"time"
)

// Defaults from DD 2.8.
const (
	// DefaultMaxSegmentSize is the default roll threshold (64 MiB).
	DefaultMaxSegmentSize int64 = 64 << 20
	// DefaultMaxKeySize is the default key limit (1 KiB).
	DefaultMaxKeySize uint32 = 1 << 10
	// DefaultMaxValueSize is the default value limit (1 MiB).
	DefaultMaxValueSize uint32 = 1 << 20
	// DefaultCompactRatio is the default garbage ratio that triggers a
	// merge (50%).
	DefaultCompactRatio = 0.5
	// DefaultCompactMinBytes is the default disk size below which no
	// automatic merge starts (16 MiB).
	DefaultCompactMinBytes int64 = 16 << 20
	// DefaultCompactMaxBytes is the default bound on the total size of a
	// step's window (256 MiB, DD 2.8).
	DefaultCompactMaxBytes int64 = 256 << 20
	// DefaultCompactInterval is the trigger period the tinycask binary
	// uses (10 s, ARCHITECTURE §12). Options leave the trigger off unless
	// CompactInterval is set.
	DefaultCompactInterval = 10 * time.Second
)

// Options configures an Engine. The zero value uses the defaults, except
// that the automatic compaction trigger is off: CompactInterval 0 disables
// it, as the -compact-interval flag's 0 does (ARCHITECTURE §12).
type Options struct {
	// MaxSegmentSize is the roll threshold. A bigger record still fits, alone
	// in its own segment.
	MaxSegmentSize int64
	// MaxKeySize is the key limit in bytes (default 1 KiB). Like MaxValueSize
	// it is write policy, checked by Put only: records already on disk are
	// read and replayed whatever their size (DD 2.8.2).
	MaxKeySize uint32
	// MaxValueSize is the value limit in bytes (default 1 MiB).
	MaxValueSize uint32
	// Now is the timestamp clock (default time.Now); tests inject a fixed one.
	Now func() time.Time
	// Logger gets warnings such as a cut torn tail (default: discard). The
	// global logger is never used.
	Logger *slog.Logger
	// Sync chooses when appends are fsynced (default SyncInterval).
	Sync SyncPolicy
	// SyncInterval is the fsync period (default 1 s). It may be set only
	// with Sync == SyncInterval (DD 2.8.3).
	SyncInterval time.Duration

	// CompactRatio is the garbage ratio, 1 - LiveBytes/DiskBytes, at which
	// the automatic trigger starts steps (default 0.5), and the share r of
	// a window a step must reclaim (DD 2.5.8). It must be in [0, 1]; 0
	// means the default.
	CompactRatio float64
	// CompactMinBytes is the DiskBytes below which the trigger never
	// starts a step (default 16 MiB), so a small store is left alone.
	CompactMinBytes int64
	// CompactMaxBytes bounds the total size of a step's window (default
	// 256 MiB); a single bigger file may still form a window on its own
	// (DD 2.5.8). It bounds the extra disk space a step needs.
	CompactMaxBytes int64
	// CompactInterval is how often the trigger checks both thresholds
	// (DD 2.8). 0 disables the trigger; Compact still works.
	CompactInterval time.Duration

	// newTicker starts the sync ticker; tests swap in a hand-driven channel.
	newTicker tickerFunc
	// newCompactTicker starts the compaction trigger's ticker, likewise.
	newCompactTicker tickerFunc
	// ignoreHints makes recovery scan every data file and leave hint files
	// alone, so tests can compare a KeyDir built from hints with one built
	// by a full scan (DD 3.4, property 7).
	ignoreHints bool
	// manualSegmentHints starts no hint writer goroutine: segments are
	// still queued, and a test writes their hints on its own goroutine
	// (writeSegmentHints), so fault injection by call count stays exact.
	manualSegmentHints bool

	// hooks are the test hooks; the zero value runs none.
	hooks testHooks
}

// testHooks are the engine's test hooks (ARCHITECTURE §6): each marks one
// point where another goroutine may interleave, so a test can pause there.
// withDefaults turns every nil hook into a no-op.
type testHooks struct {
	// afterTick runs after each interval sync; tests wait on it.
	afterTick func()
	// afterCompactCheck runs after each check of the compaction trigger,
	// once the merge it started (if any) has returned; tests wait on it.
	afterCompactCheck func()
	// afterEnqueue runs in commit once the request has joined the queue,
	// with no lock held, before it leads or waits; the leader check belongs
	// to the same critical section as the join (DD 2.3.1 step 2).
	afterEnqueue func()
	// afterAppend runs in the commit leader right after a frame lands,
	// with the writer lock held, before KeyDir is updated.
	afterAppend func()
	// afterDeleteCheck runs between a Delete's "key exists" check and its
	// append, with the writer lock held.
	afterDeleteCheck func()
	// afterLookup runs in Get between the KeyDir lookup and the read.
	afterLookup func()
	// afterCopy runs in a compaction once every live record is copied,
	// before the output is synced; no engine lock is held.
	afterCopy func()
	// afterSwap runs in a compaction after the KeyDir swap, before the
	// inputs are dropped; no engine lock is held.
	afterSwap func()
	// afterSegmentHint runs in the hint writer after each segment hint it
	// tried, written or not; no engine lock is held. Tests wait on it.
	afterSegmentHint func()
}

// compactDefaults fills and checks the compaction trigger's fields.
func (o Options) compactDefaults() (Options, error) {
	// Written so that NaN fails too.
	if !(o.CompactRatio >= 0 && o.CompactRatio <= 1) {
		return o, fmt.Errorf("engine: CompactRatio %v is outside [0, 1]", o.CompactRatio)
	}
	if o.CompactRatio == 0 {
		o.CompactRatio = DefaultCompactRatio
	}
	if o.CompactMinBytes < 0 {
		return o, fmt.Errorf("engine: CompactMinBytes %d is negative", o.CompactMinBytes)
	}
	if o.CompactMinBytes == 0 {
		o.CompactMinBytes = DefaultCompactMinBytes
	}
	if o.CompactMaxBytes < 0 {
		return o, fmt.Errorf("engine: CompactMaxBytes %d is negative", o.CompactMaxBytes)
	}
	if o.CompactMaxBytes == 0 {
		o.CompactMaxBytes = DefaultCompactMaxBytes
	}
	if o.CompactInterval < 0 {
		return o, fmt.Errorf("engine: CompactInterval %v is negative", o.CompactInterval)
	}
	if o.newCompactTicker == nil {
		o.newCompactTicker = realTicker
	}
	return o, nil
}

// withDefaults fills zero fields and rejects impossible values.
func (o Options) withDefaults() (Options, error) {
	if o.MaxSegmentSize < 0 {
		return o, fmt.Errorf("engine: MaxSegmentSize %d is negative", o.MaxSegmentSize)
	}
	if o.MaxSegmentSize == 0 {
		o.MaxSegmentSize = DefaultMaxSegmentSize
	}
	if o.MaxKeySize == 0 {
		o.MaxKeySize = DefaultMaxKeySize
	}
	if o.MaxValueSize == 0 {
		o.MaxValueSize = DefaultMaxValueSize
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Sync > SyncNever {
		return o, fmt.Errorf("engine: unknown sync policy %v", o.Sync)
	}
	if o.SyncInterval < 0 {
		return o, fmt.Errorf("engine: SyncInterval %v is negative", o.SyncInterval)
	}
	if o.SyncInterval != 0 && o.Sync != SyncInterval {
		return o, fmt.Errorf("engine: SyncInterval %v is only valid with sync policy %v, not %v (DD 2.8.3)",
			o.SyncInterval, SyncInterval, o.Sync)
	}
	if o.SyncInterval == 0 {
		o.SyncInterval = DefaultSyncInterval
	}
	if o.newTicker == nil {
		o.newTicker = realTicker
	}
	o, err := o.compactDefaults()
	if err != nil {
		return o, err
	}
	h := &o.hooks
	hooks := []*func(){
		&h.afterTick, &h.afterCompactCheck, &h.afterEnqueue, &h.afterAppend, &h.afterDeleteCheck,
		&h.afterLookup, &h.afterCopy, &h.afterSwap, &h.afterSegmentHint,
	}
	for _, hook := range hooks {
		if *hook == nil {
			*hook = func() {}
		}
	}
	return o, nil
}
