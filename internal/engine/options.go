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
)

// Options configures an Engine. The zero value uses the defaults.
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

	// newTicker starts the sync ticker; tests swap in a hand-driven channel.
	newTicker tickerFunc

	// Test hooks (ARCHITECTURE §6): each marks one point where another
	// goroutine may interleave, so a test can pause there. All default to
	// no-ops.

	// afterTick runs after each interval sync; tests wait on it.
	afterTick func()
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
	hooks := []*func(){&o.afterTick, &o.afterAppend, &o.afterDeleteCheck, &o.afterLookup, &o.afterCopy, &o.afterSwap}
	for _, hook := range hooks {
		if *hook == nil {
			*hook = func() {}
		}
	}
	return o, nil
}
