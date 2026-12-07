package engine

import (
	"bytes"
	"flag"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"

	"github.com/Maks9m/TinyCask/internal/storage"
	"github.com/Maks9m/TinyCask/internal/vfs/simfs"
)

// DD 3.4 property 1: a random history of PUT/DELETE/GET/COMPACT/merge
// steps with several restarts of both kinds, torn writes, quota cuts, I/O
// errors and limit changes between runs is compared with a reference model
// after every step. Failing cases are shrunk by rapid and kept under
// testdata/rapid/TestModel_EngineMatchesModel/, which every run replays.

// iterationsFlag sets how many histories TestModel_EngineMatchesModel
// checks; 0 keeps rapid's own count (-rapid.checks, default 100).
var iterationsFlag = flag.Int("iterations", 0, "histories TestModel_EngineMatchesModel checks (0: -rapid.checks)")

// engineModel is the reference model of one history. states holds every
// state the engine went through since the last Open: states[0] is what
// recovery returned, and each acknowledged write that changed something
// appends one.
type engineModel struct {
	states []map[string][]byte
	// durable indexes the newest state a power loss may not go behind: the
	// last durability point of DD 2.7.1 (an SyncAlways batch, a tick, a
	// roll, Open, a clean Close).
	durable int
	// pending is the state if a write whose outcome is unknown applied
	// (DD 2.3.3.1): it failed and left the store refusing writes. Nil if
	// there is none.
	pending map[string][]byte
	// readOnly and compactions are what Stats must report.
	readOnly    bool
	compactions uint64
}

func newEngineModel() *engineModel {
	return &engineModel{states: []map[string][]byte{{}}}
}

func (m *engineModel) cur() map[string][]byte { return m.states[len(m.states)-1] }

// last is the index of the current state.
func (m *engineModel) last() int { return len(m.states) - 1 }

// next is the state after a PUT (or DELETE) of key.
func (m *engineModel) next(key string, value []byte, del bool) map[string][]byte {
	n := maps.Clone(m.cur())
	if del {
		delete(n, key)
	} else {
		n[key] = value
	}
	return n
}

func (m *engineModel) ack(state map[string][]byte) { m.states = append(m.states, state) }

func (m *engineModel) markDurable() { m.durable = m.last() }

// recover checks the state an Open returned and starts a new lineage from
// it. After a process crash nothing acknowledged is lost; after a power
// loss the state is one the history went through, no older than the last
// durability point (DD 2.7.1). Either way an interrupted write is applied
// fully or not at all.
func (m *engineModel) recover(t *rapid.T, got map[string][]byte, powerLoss bool) {
	from := m.last()
	if powerLoss {
		from = m.durable
	}
	candidates := slices.Clone(m.states[from:])
	if m.pending != nil {
		candidates = append(candidates, m.pending)
	}
	if !slices.ContainsFunc(candidates, func(s map[string][]byte) bool { return sameState(s, got) }) {
		t.Fatalf("recovered state %s is none of the %d allowed (power loss %v, durable %d of %d): want one of %s",
			showState(got), len(candidates), powerLoss, m.durable, m.last(), showStates(candidates))
	}
	*m = engineModel{states: []map[string][]byte{got}}
}

func sameState(a, b map[string][]byte) bool {
	return maps.EqualFunc(a, b, bytes.Equal)
}

// showState prints a state with long values shortened.
func showState(s map[string][]byte) string {
	keys := slices.Sorted(maps.Keys(s))
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(' ')
		}
		v := s[k]
		if len(v) > 8 {
			fmt.Fprintf(&b, "%s:%x…(%d)", k, v[:8], len(v))
		} else {
			fmt.Fprintf(&b, "%s:%x", k, v)
		}
	}
	b.WriteByte('}')
	return b.String()
}

func showStates(ss []map[string][]byte) string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = showState(s)
	}
	return fmt.Sprint(out)
}

// liveBytes is what Stats.LiveBytes must be for state s.
func liveBytes(s map[string][]byte) int64 {
	var total int64
	for k, v := range s {
		total += storage.RecordSize(len(k), uint32(len(v)))
	}
	return total
}

// engineState reads every key the model uses back from e.
func engineState(t *rapid.T, e *Engine) map[string][]byte {
	got := make(map[string][]byte)
	for i := range propKeys {
		key := fmt.Sprintf("k%d", i)
		v, err := e.Get([]byte(key))
		if err == nil {
			got[key] = v
			continue
		}
		require.ErrorIs(t, err, ErrKeyNotFound, key)
	}
	return got
}

// checkModel is the per-step oracle: Get agrees with the model for every
// key, and Stats with its size, live bytes, mode and merge count.
func checkModel(t *rapid.T, e *Engine, m *engineModel) {
	requireModel(t, e, m.cur())
	st := e.Stats()
	require.Equal(t, len(m.cur()), st.Keys, "Stats.Keys")
	require.Equal(t, liveBytes(m.cur()), st.LiveBytes, "Stats.LiveBytes")
	require.Equal(t, m.readOnly, st.ReadOnly, "Stats.ReadOnly")
	require.Equal(t, m.compactions, st.Compactions, "Stats.Compactions")
}

// setRapidChecks makes rapid check n cases in this test (rapid has no
// per-call count), restoring the old value afterwards. The test must not
// be parallel: parallel tests resume only after it ends, so none of them
// reads the flag meanwhile.
func setRapidChecks(t *testing.T, n int) {
	t.Helper()
	if n <= 0 {
		return
	}
	f := flag.Lookup("rapid.checks")
	require.NotNil(t, f, "rapid registers -rapid.checks")
	old := f.Value.String()
	require.NoError(t, f.Value.Set(strconv.Itoa(n)))
	t.Cleanup(func() { require.NoError(t, f.Value.Set(old)) })
}

// TestModel_EngineMatchesModel is DD 3.4 property 1 (DD 2.7.1, DD 2.3.3.1,
// DD 2.3.1.7). Each history has
// several runs; a run draws its sync policy and limits (DD 2.8.2: limits
// may change between runs), then random steps, then a restart of a drawn
// kind, with at least one process crash and one power loss per history.
// It must not call t.Parallel: setRapidChecks changes a global flag.
func TestModel_EngineMatchesModel(t *testing.T) {
	setRapidChecks(t, *iterationsFlag)
	rapid.Check(t, func(rt *rapid.T) {
		r := &modelRun{t: rt, tb: rapidTB{TB: t, rt: rt}, fsys: simfs.New(), m: newEngineModel()}
		r.open(false)
		runs := rapid.IntRange(3, 6).Draw(rt, "runs")
		var sawCrash, sawPowerLoss bool
		for i := range runs {
			crashed := r.steps()
			kind := r.drawRestart(crashed)
			switch {
			case i == runs-2 && !sawCrash:
				kind = restartCrash
			case i == runs-1 && !sawPowerLoss:
				kind = restartPowerLoss
			case i == runs-1 && !sawCrash:
				kind = restartCrash
			}
			sawCrash = sawCrash || kind == restartCrash
			sawPowerLoss = sawPowerLoss || kind.powerLoss()
			r.restart(kind)
		}
		if r.m.readOnly {
			require.Error(rt, r.e.Close())
			return
		}
		require.NoError(rt, r.e.Close())
	})
}

// restartKind is how a run ends.
type restartKind int

const (
	restartCrash          restartKind = iota // process crash: every byte survives
	restartPowerLoss                         // power loss: unsynced bytes are lost
	restartPrefix                            // power loss keeping a random prefix of unsynced bytes
	restartClean                             // Close, then Open
	restartCleanPowerLoss                    // Close, then a power loss
	restartKinds
)

func (k restartKind) powerLoss() bool {
	return k == restartPowerLoss || k == restartPrefix || k == restartCleanPowerLoss
}

// drawRestart draws how a run ends; after a crash only a crash restart is
// possible.
func (r *modelRun) drawRestart(crashed bool) restartKind {
	if crashed {
		return restartKind(rapid.IntRange(0, int(restartPrefix)).Draw(r.t, "restart after crash"))
	}
	return restartKind(rapid.IntRange(0, int(restartKinds)-1).Draw(r.t, "restart"))
}

// restart ends the run as kind says and opens the next one.
func (r *modelRun) restart(kind restartKind) {
	switch kind {
	case restartCrash, restartPowerLoss, restartPrefix:
		if !r.fsys.Crashed() {
			r.fsys.Crash()
		}
		require.Error(r.t, r.e.Close(), "Close after a crash")
	default:
		err := r.e.Close()
		switch {
		case r.m.readOnly:
			// A damaged store is never fsynced again (DD 2.7.3), so this
			// Close is no durability point, whatever it returns.
		case err == nil:
			r.m.markDurable() // Close synced everything (DD 2.7.2)
		default:
			r.t.Fatalf("Close of a writable engine failed: %v", err)
		}
	}
	switch kind {
	case restartCrash:
		r.fsys.Restart(simfs.KeepAll)
	case restartPowerLoss, restartCleanPowerLoss:
		r.fsys.Restart(simfs.LoseUnsynced)
	case restartPrefix:
		seed := rapid.Uint64().Draw(r.t, "prefix seed")
		r.fsys.Restart(simfs.KeepUnsyncedPrefix(rand.New(rand.NewPCG(seed, seed))))
	}
	r.open(kind.powerLoss())
}
