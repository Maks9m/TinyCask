package server

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"sync"
	"testing"

	"github.com/Maks9m/TinyCask/internal/engine"
)

// fakeStore is an in-memory Store. Like the engine it rejects empty keys
// (DD 2.1.1 item 1). Tests set err to make every call fail, and the block*
// channels to hold a call until they are closed.
type fakeStore struct {
	// mu guards every field below.
	mu          sync.Mutex
	data        map[string][]byte
	err         error
	compactions uint64
	// entered gets a value when Put or Compact starts, if non-nil.
	entered chan string
	// blockPut, if non-nil, holds Put until it is closed.
	blockPut chan struct{}
	// compactWaitsForCtx makes Compact return only when its ctx ends.
	compactWaitsForCtx bool
}

func newFakeStore() *fakeStore {
	return &fakeStore{data: make(map[string][]byte)}
}

// enter announces op on entered (outside mu, so the test may call the store
// while it receives) and returns the block channel and injected error.
func (f *fakeStore) enter(op string) (chan struct{}, error) {
	f.mu.Lock()
	entered, block, err := f.entered, f.blockPut, f.err
	f.mu.Unlock()
	if entered != nil {
		entered <- op
	}
	return block, err
}

func (f *fakeStore) Put(key, value []byte) error {
	block, err := f.enter("put")
	if block != nil {
		<-block
	}
	if err != nil {
		return err
	}
	if len(key) == 0 {
		return engine.ErrInvalidKey
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.data[string(key)] = bytes.Clone(value)
	return nil
}

func (f *fakeStore) Get(key []byte) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	if len(key) == 0 {
		return nil, engine.ErrInvalidKey
	}
	v, ok := f.data[string(key)]
	if !ok {
		return nil, engine.ErrKeyNotFound
	}
	return bytes.Clone(v), nil
}

func (f *fakeStore) Delete(key []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	if len(key) == 0 {
		return engine.ErrInvalidKey
	}
	if _, ok := f.data[string(key)]; !ok {
		return engine.ErrKeyNotFound
	}
	delete(f.data, string(key))
	return nil
}

func (f *fakeStore) Compact(ctx context.Context) error {
	if _, err := f.enter("compact"); err != nil {
		return err
	}
	f.mu.Lock()
	wait := f.compactWaitsForCtx
	f.mu.Unlock()
	if wait {
		<-ctx.Done()
		return fmt.Errorf("fake compact: %w", ctx.Err())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.compactions++
	return nil
}

func (f *fakeStore) Stats() engine.Stats {
	f.mu.Lock()
	defer f.mu.Unlock()
	var live int64
	for k, v := range f.data {
		live += int64(len(k) + len(v))
	}
	return engine.Stats{
		Keys: len(f.data), Segments: 1, DataFiles: 1,
		LiveBytes: live, DiskBytes: 2 * live, GarbageRatio: 0.5,
		Compactions: f.compactions,
	}
}

func (f *fakeStore) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// testLogger returns a logger writing into a buffer the test can read.
func testLogger(tb testing.TB) (*slog.Logger, *syncBuffer) {
	tb.Helper()
	buf := &syncBuffer{}
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})), buf
}

// syncBuffer is a bytes.Buffer safe for the server's goroutines.
type syncBuffer struct {
	// mu guards buf.
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
