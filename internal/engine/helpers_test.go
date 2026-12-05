package engine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io/fs"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// Shared engine test fixtures (ARCHITECTURE §13, "Shared helpers").

const (
	testDir         = "/db/data"
	testSegmentSize = 4 << 10 // 4 KiB: rolls after a handful of records
)

// testClock is the fixed time every test engine stamps records with.
func testClock() time.Time { return time.Unix(1_700_000_000, 0) }

// limits are the Put size limits a test engine runs with. Zero fields mean
// the engine defaults (DD 2.8), so limits{} says "limits don't matter here".
type limits struct{ key, value uint32 }

// testOptions keeps the default SyncInterval policy but with a ticker that
// never fires, so no test depends on wall-clock time.
func testOptions(lim limits) Options {
	return Options{
		MaxSegmentSize: testSegmentSize,
		MaxKeySize:     lim.key,
		MaxValueSize:   lim.value,
		Now:            testClock,
		newTicker:      silentTicker,
	}
}

// silentTicker is a tickerFunc whose channel never delivers.
func silentTicker(time.Duration) (<-chan time.Time, func()) {
	return nil, func() {}
}

// openTest opens an engine on fsys and closes it at the end of the test.
func openTest(tb testing.TB, fsys vfs.FS, opts Options) *Engine {
	tb.Helper()
	e, err := Open(fsys, testDir, opts)
	require.NoError(tb, err)
	tb.Cleanup(func() { require.NoError(tb, e.Close()) })
	return e
}

// openSim opens an engine with test options on a fresh SimFS.
func openSim(tb testing.TB) (*Engine, *simfs.SimFS) {
	tb.Helper()
	fsys := simfs.New()
	return openTest(tb, fsys, testOptions(limits{})), fsys
}

// reopen opens an engine on dir, closes it at test end and runs every
// post-recovery check of ARCHITECTURE §13 (DD 3.4, "Додатково"):
//
//  1. and 2. checkInvariants: KeyDir equals the log, every entry decodes;
//  3. no byte range recovery removed held a whole valid record;
//  4. every data file's synced size equals its size.
//
// sim is the test's SimFS for check 4; pass nil on OSFS, which cannot report
// a synced size.
func reopen(tb testing.TB, fsys vfs.FS, sim *simfs.SimFS, dir string, opts Options) *Engine {
	tb.Helper()
	before := snapshot(tb, fsys, dir)
	e, err := Open(fsys, dir, opts)
	require.NoError(tb, err)
	tb.Cleanup(func() { require.NoError(tb, e.Close()) })

	checkInvariants(tb, fsys, dir, e)
	checkRemovedRanges(tb, before, snapshot(tb, fsys, dir))
	if sim != nil {
		checkSynced(tb, sim, fsys, dir)
	}
	return e
}

// history drives an engine and remembers what every key must hold.
type history struct {
	live map[string]string
	gone map[string]bool
}

func newHistory() *history {
	return &history{live: make(map[string]string), gone: make(map[string]bool)}
}

func (h *history) put(tb testing.TB, e *Engine, key, value string) {
	tb.Helper()
	require.NoError(tb, e.Put([]byte(key), []byte(value)))
	h.live[key] = value
	delete(h.gone, key)
}

func (h *history) del(tb testing.TB, e *Engine, key string) {
	tb.Helper()
	require.NoError(tb, e.Delete([]byte(key)))
	delete(h.live, key)
	h.gone[key] = true
}

// check asserts e returns every live value and none of the deleted keys.
func (h *history) check(tb testing.TB, e *Engine) {
	tb.Helper()
	for k, v := range h.live {
		assertValue(tb, e, k, v)
	}
	for k := range h.gone {
		_, err := e.Get([]byte(k))
		assert.ErrorIs(tb, err, ErrKeyNotFound, k)
	}
	assert.Equal(tb, len(h.live), e.Stats().Keys)
}

// liveBytes is the record size of every live key: what liveBytes must be.
func (h *history) liveBytes() int64 {
	var total int64
	for k, v := range h.live {
		total += recordSize(k, v)
	}
	return total
}

// buildMultiSegment writes keys across several segments through the engine,
// closes it, and returns the history, the highest file and its size.
func buildMultiSegment(tb testing.TB, fsys vfs.FS, dir string) (h *history, last string, size int64) {
	tb.Helper()
	e, err := Open(fsys, dir, testOptions(limits{}))
	require.NoError(tb, err)
	h = newHistory()
	for i := range 30 {
		h.put(tb, e, numKey(i), strings.Repeat("x", 200))
	}
	h.put(tb, e, numKey(0), "overwritten")
	h.del(tb, e, numKey(1))
	require.NoError(tb, e.Close())

	files := dataFiles(tb, fsys, dir)
	require.GreaterOrEqual(tb, len(files), 2)
	last = files[len(files)-1]
	return h, last, fileSize(tb, fsys, dir, last)
}

func numKey(i int) string { return fmt.Sprintf("key-%02d", i) }

func seg(id uint32) storage.FileName { return storage.FileName{Kind: storage.KindSegment, ID: id} }

func compact(id uint32) storage.FileName { return storage.FileName{Kind: storage.KindCompact, ID: id} }

func tmp(id uint32) storage.FileName { return storage.FileName{Kind: storage.KindCompactTmp, ID: id} }

func putRec(key, value string) storage.Record {
	return storage.Record{
		Timestamp: uint64(testClock().UnixNano()), Type: storage.TypePut, Key: []byte(key), Value: []byte(value),
	}
}

func delRec(key string) storage.Record {
	return storage.Record{Timestamp: uint64(testClock().UnixNano()), Type: storage.TypeDelete, Key: []byte(key)}
}

// recordSize is the frame size of a PUT of key and value.
func recordSize(key, value string) int64 {
	return storage.RecordSize(len(key), uint32(len(value)))
}

func encodeRecs(tb testing.TB, recs ...storage.Record) []byte {
	tb.Helper()
	var out []byte
	for _, r := range recs {
		frame, err := storage.Encode(r)
		require.NoError(tb, err)
		out = append(out, frame...)
	}
	return out
}

// writeDataFile creates dir/base holding recs and returns its size. With
// sync false the bytes stay unsynced, as after a crash before any fsync, so
// a power loss before recovery syncs the file would drop them.
func writeDataFile(tb testing.TB, fsys vfs.FS, dir, base string, sync bool, recs ...storage.Record) int64 {
	tb.Helper()
	require.NoError(tb, fsys.MkdirAll(dir))
	f, err := fsys.Create(filepath.Join(dir, base))
	require.NoError(tb, err)
	data := encodeRecs(tb, recs...)
	if len(data) > 0 {
		_, err = f.Write(data)
		require.NoError(tb, err)
	}
	if sync {
		require.NoError(tb, f.Sync())
	}
	require.NoError(tb, f.Close())
	return int64(len(data))
}

// appendBytes appends raw bytes to an existing file, unsynced.
func appendBytes(tb testing.TB, fsys vfs.FS, dir, base string, data []byte) {
	tb.Helper()
	f, err := fsys.Open(filepath.Join(dir, base))
	require.NoError(tb, err)
	_, err = f.Write(data)
	require.NoError(tb, err)
	require.NoError(tb, f.Close())
}

// flipByte inverts one byte in place. Write always appends, so the file is
// read, cut to zero and rewritten.
func flipByte(tb testing.TB, fsys vfs.FS, dir, base string, off int64) {
	tb.Helper()
	data := []byte(snapshot(tb, fsys, dir)[base])
	require.Less(tb, off, int64(len(data)))
	data[off] ^= 0xff
	f, err := fsys.Open(filepath.Join(dir, base))
	require.NoError(tb, err)
	require.NoError(tb, f.Truncate(0))
	_, err = f.Write(data)
	require.NoError(tb, err)
	require.NoError(tb, f.Close())
}

// snapshot returns every file in dir but LOCK with its contents ({} if dir
// is missing).
func snapshot(tb testing.TB, fsys vfs.FS, dir string) map[string]string {
	tb.Helper()
	out := make(map[string]string)
	names, err := fsys.List(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return out
	}
	require.NoError(tb, err)
	for _, base := range names {
		if base == lockFileName {
			continue // created by Lock itself, before recovery reads anything
		}
		out[base] = string(readFile(tb, fsys, filepath.Join(dir, base)))
	}
	return out
}

// readFile returns a whole file's bytes, read straight from the FS.
func readFile(tb testing.TB, fsys vfs.FS, path string) []byte {
	tb.Helper()
	f, err := fsys.Open(path)
	require.NoError(tb, err)
	defer func() { require.NoError(tb, f.Close()) }()
	size, err := f.Size()
	require.NoError(tb, err)
	buf := make([]byte, size)
	if size > 0 {
		_, err = f.ReadAt(buf, 0)
		require.NoError(tb, err)
	}
	return buf
}

// maxDataID returns the highest data-file ID in dir, or 0 if there is none.
func maxDataID(tb testing.TB, fsys vfs.FS, dir string) uint32 {
	tb.Helper()
	var maxID uint32
	for base := range snapshot(tb, fsys, dir) {
		name, ok, err := storage.ParseFileName(base)
		require.NoError(tb, err)
		if ok {
			maxID = max(maxID, name.ID)
		}
	}
	return maxID
}

// dataFiles returns the data files in dir, in ID order.
func dataFiles(tb testing.TB, fsys vfs.FS, dir string) []string {
	tb.Helper()
	names, err := fsys.List(dir)
	require.NoError(tb, err)
	var out []string
	for _, n := range names {
		_, ok, err := storage.ParseFileName(n)
		require.NoError(tb, err)
		if ok {
			out = append(out, n)
		}
	}
	return out
}

// fileSize returns a file's length as the FS reports it, bypassing the engine.
func fileSize(tb testing.TB, fsys vfs.FS, dir, base string) int64 {
	tb.Helper()
	f, err := fsys.Open(filepath.Join(dir, base))
	require.NoError(tb, err)
	defer func() { require.NoError(tb, f.Close()) }()
	size, err := f.Size()
	require.NoError(tb, err)
	return size
}

// totalFileSize sums the sizes of every data file in dir.
func totalFileSize(tb testing.TB, fsys vfs.FS, dir string) int64 {
	tb.Helper()
	var total int64
	for _, n := range dataFiles(tb, fsys, dir) {
		total += fileSize(tb, fsys, dir, n)
	}
	return total
}

// requireLockFree checks that LOCK in dir can be taken, i.e. no engine holds it.
func requireLockFree(tb testing.TB, fsys vfs.FS, dir string) {
	tb.Helper()
	l, err := fsys.Lock(filepath.Join(dir, lockFileName))
	require.NoError(tb, err)
	require.NoError(tb, l.Close())
}

// Header field offsets from DD 2.2.1, for building damaged records.
const (
	hdrCRCSize    = 4
	hdrTypeOff    = hdrCRCSize + 8 // after CRC32 and Timestamp
	hdrKeySizeOff = hdrTypeOff + 1
	hdrValSizeOff = hdrKeySizeOff + 4
	badRecordType = 9
)

// damage is a cut or corrupt record to append after valid data.
type damage struct {
	name string
	// rule is the storage violation name the scan must report: tests pick
	// cases by it and check it appears in the error.
	rule  string
	bytes []byte
}

// damages covers every structure rule a scan can meet (DD 2.2.1). Each case
// breaks exactly one rule: where the rule is not the CRC, the CRC is fixed.
// None holds a whole valid record, so each is a torn tail by DD 2.4.4.
func damages(tb testing.TB) []damage {
	tb.Helper()
	frame := encodeRecs(tb, putRec("torn", "value"))
	edit := func(f func(b []byte)) []byte {
		b := bytes.Clone(frame)
		f(b)
		binary.LittleEndian.PutUint32(b, crc32.ChecksumIEEE(b[hdrCRCSize:]))
		return b
	}
	keyAndValue := uint32(len(frame) - storage.HeaderSize)
	return []damage{
		{"cut inside the header", "short header", frame[:storage.HeaderSize-1]},
		{"cut inside the value", "short payload", frame[:len(frame)-1]},
		{"4 GiB value length", "short payload", edit(func(b []byte) {
			binary.LittleEndian.PutUint32(b[hdrValSizeOff:], math.MaxUint32)
		})},
		{"flipped value byte", "checksum mismatch", func() []byte {
			b := bytes.Clone(frame)
			b[len(b)-1] ^= 0xff
			return b
		}()},
		{"unknown type", "unknown record type", edit(func(b []byte) { b[hdrTypeOff] = badRecordType })},
		{"empty key", "empty key", edit(func(b []byte) {
			binary.LittleEndian.PutUint32(b[hdrKeySizeOff:], 0)
			binary.LittleEndian.PutUint32(b[hdrValSizeOff:], keyAndValue)
		})},
		{"tombstone with a value", "tombstone with non-zero value size", edit(func(b []byte) {
			b[hdrTypeOff] = byte(storage.TypeDelete)
		})},
	}
}

// damageByRule returns the first damage case for a violation name.
func damageByRule(tb testing.TB, rule string) damage {
	tb.Helper()
	for _, d := range damages(tb) {
		if d.rule == rule {
			return d
		}
	}
	require.Failf(tb, "no damage case", "rule %q", rule)
	return damage{}
}

// errInjected is what faultFS returns for an armed fault.
var errInjected = errors.New("injected fault")

// fsOp names an operation faultFS can fail.
type fsOp string

const (
	opCreate   fsOp = "create"
	opOpen     fsOp = "open"
	opRemove   fsOp = "remove"
	opList     fsOp = "list"
	opSyncDir  fsOp = "syncdir"
	opWrite    fsOp = "write"
	opRead     fsOp = "read"
	opSync     fsOp = "sync"
	opTruncate fsOp = "truncate"
)

// fault is a one-shot failure of the next call of an operation.
type fault struct {
	err error
	n   int // bytes applied before err (write only)
	// after is how many ReadAt calls succeed before err (read only).
	after int
}

// faultFS wraps a SimFS and fails chosen operations once. It is a minimal
// stand-in for SimFS fault injection; G2 replaces it with simfs.FailNth.
type faultFS struct {
	vfs.FS
	// sim is the wrapped SimFS, for reopen's synced-size check.
	sim *simfs.SimFS

	// mu protects armed.
	mu    sync.Mutex
	armed map[fsOp]fault
}

func newFaultFS() *faultFS {
	sim := simfs.New()
	return &faultFS{FS: sim, sim: sim, armed: make(map[fsOp]fault)}
}

// arm makes the next call of op fail with f.
func (f *faultFS) arm(op fsOp, flt fault) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.armed[op] = flt
}

func (f *faultFS) take(op fsOp) (fault, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	flt, ok := f.armed[op]
	delete(f.armed, op)
	return flt, ok
}

func (f *faultFS) Create(name string) (vfs.File, error) {
	if flt, ok := f.take(opCreate); ok {
		return nil, flt.err
	}
	file, err := f.FS.Create(name)
	if err != nil {
		return nil, err
	}
	return &faultFile{File: file, fs: f}, nil
}

func (f *faultFS) Open(name string) (vfs.File, error) {
	if flt, ok := f.take(opOpen); ok {
		return nil, flt.err
	}
	file, err := f.FS.Open(name)
	if err != nil {
		return nil, err
	}
	return &faultFile{File: file, fs: f}, nil
}

func (f *faultFS) Remove(name string) error {
	if flt, ok := f.take(opRemove); ok {
		return flt.err
	}
	return f.FS.Remove(name)
}

func (f *faultFS) List(dir string) ([]string, error) {
	if flt, ok := f.take(opList); ok {
		return nil, flt.err
	}
	return f.FS.List(dir)
}

func (f *faultFS) SyncDir(dir string) error {
	if flt, ok := f.take(opSyncDir); ok {
		return flt.err
	}
	return f.FS.SyncDir(dir)
}

// faultFile is a File created through faultFS.
type faultFile struct {
	vfs.File
	fs *faultFS
}

func (f *faultFile) Write(p []byte) (int, error) {
	flt, ok := f.fs.take(opWrite)
	if !ok {
		return f.File.Write(p)
	}
	n := min(flt.n, len(p))
	if n > 0 {
		if _, err := f.File.Write(p[:n]); err != nil {
			return 0, err
		}
	}
	return n, flt.err
}

func (f *faultFile) ReadAt(p []byte, off int64) (int, error) {
	if flt, ok := f.fs.takeRead(); ok {
		return 0, flt.err
	}
	return f.File.ReadAt(p, off)
}

// takeRead counts a ReadAt against an armed read fault: it lets fault.after
// calls through, then fires once.
func (f *faultFS) takeRead() (fault, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	flt, ok := f.armed[opRead]
	if !ok {
		return fault{}, false
	}
	if flt.after > 0 {
		flt.after--
		f.armed[opRead] = flt
		return fault{}, false
	}
	delete(f.armed, opRead)
	return flt, true
}

func (f *faultFile) Sync() error {
	if flt, ok := f.fs.take(opSync); ok {
		return flt.err
	}
	return f.File.Sync()
}

func (f *faultFile) Truncate(size int64) error {
	if flt, ok := f.fs.take(opTruncate); ok {
		return flt.err
	}
	return f.File.Truncate(size)
}
