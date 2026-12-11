package engine

import (
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"pgregory.net/rapid"
)

// Generators of the properties (DD 3.4). rapid favors small numbers, so
// sizes are drawn as weighted classes that reach the boundaries of the
// record format and the write policy (DD 2.2.1, DD 2.8.2), not as one
// uniform range.

// propValueSizes are the value sizes drawn as classes: empty, one byte,
// around the one-byte length boundary 255/256, a page and 64 KiB.
func propValueSizes() []int { return []int{0, 1, 100, 255, 256, 4096, 65536} }

// maxRandomValueSize bounds the random class, so a run with the 1 MiB
// default limit stays quick.
const maxRandomValueSize = 70_000

// valueLenGen draws a value length for the value limit maxValue: one of
// propValueSizes that fits, the limit, the limit + 1 (refused by Put), or a
// random length.
func valueLenGen(maxValue uint32) *rapid.Generator[int] {
	limit := int(maxValue)
	return rapid.Custom(func(t *rapid.T) int {
		sizes := propValueSizes()
		switch class := rapid.IntRange(0, len(sizes)+2).Draw(t, "value size class"); {
		case class < len(sizes) && sizes[class] <= limit:
			return sizes[class]
		case class == len(sizes):
			return limit
		case class == len(sizes)+1:
			return limit + 1
		default:
			return rapid.IntRange(0, min(limit, maxRandomValueSize)).Draw(t, "value size")
		}
	})
}

// propValue draws a value of a drawn length. Its bytes come from a drawn
// seed, so a 64 KiB value costs one draw, not 65,536.
func propValue(t *rapid.T, maxValue uint32) []byte {
	n := valueLenGen(maxValue).Draw(t, "value length")
	seed := rapid.Uint64().Draw(t, "value seed")
	v := make([]byte, n)
	rng := rand.New(rand.NewPCG(seed, seed))
	for i := range v {
		v[i] = byte(rng.Uint32())
	}
	return v
}

// propKeyNames are the propKeys keys the properties draw from, for the key
// limit maxKey. Key i starts with 'a'+i, so the keys differ, and their
// lengths run from 1 to the limit + 1: the last is always refused by Put
// (DD 2.8.2), the others are stored, overwritten and deleted.
func propKeyNames(maxKey uint32) []string {
	limit := int(maxKey)
	lengths := [propKeys]int{1, 2, min(8, limit), max(1, limit/2), limit, limit + 1}
	keys := make([]string, propKeys)
	for i, n := range lengths {
		key := make([]byte, n)
		key[0] = byte('a' + i)
		for j := 1; j < n; j++ {
			key[j] = 'k'
		}
		keys[i] = string(key)
	}
	return keys
}

// propLimits draws the write policy of a run (DD 2.8.2), so the properties
// see more than the defaults: a key limit of 8 B, 64 B or the default
// 1 KiB, and a value limit from 64 B to the default 1 MiB.
func propLimits() *rapid.Generator[limits] {
	return rapid.Custom(func(t *rapid.T) limits {
		return limits{
			key:   rapid.SampledFrom([]uint32{8, 64, DefaultMaxKeySize}).Draw(t, "key limit"),
			value: rapid.SampledFrom([]uint32{64, 256, 4096, 65536, DefaultMaxValueSize}).Draw(t, "value limit"),
		}
	})
}

// syncPolicyGen draws one of the three sync policies (DD 2.7.1).
func syncPolicyGen() *rapid.Generator[SyncPolicy] {
	return rapid.SampledFrom([]SyncPolicy{SyncAlways, SyncInterval, SyncNever})
}

// reachExamples is how many examples the reach tests take of a generator.
const reachExamples = 1000

// The generators reach the boundaries they are meant to: in 1,000 draws,
// every value size class, the limit and the limit + 1, every key limit and
// value limit, and every sync policy appear (DD 3.4: a property is only as
// strong as its inputs).
func TestPropertyGen_Reach(t *testing.T) {
	t.Parallel()
	lens := map[int]bool{}
	const limit = 65536
	gen := valueLenGen(limit)
	for i := range reachExamples {
		lens[gen.Example(i)] = true
	}
	for _, n := range append(propValueSizes(), limit+1) {
		assert.True(t, lens[n], "value length %d never drawn", n)
	}
	classes := map[int]bool{limit: true, limit + 1: true}
	for _, n := range propValueSizes() {
		classes[n] = true
	}
	others := 0
	for n := range lens {
		if !classes[n] {
			others++
		}
	}
	assert.Greater(t, others, 10, "the random class draws many lengths")

	keyLimits, valueLimits := map[uint32]bool{}, map[uint32]bool{}
	limGen := propLimits()
	for i := range reachExamples {
		l := limGen.Example(i)
		keyLimits[l.key], valueLimits[l.value] = true, true
	}
	assert.Len(t, keyLimits, 3, "every key limit is drawn")
	assert.Len(t, valueLimits, 5, "every value limit is drawn")

	policies := map[SyncPolicy]bool{}
	polGen := syncPolicyGen()
	for i := range reachExamples {
		policies[polGen.Example(i)] = true
	}
	assert.Len(t, policies, 3, "every sync policy is drawn")
}

// The keys run from 1 byte to the limit + 1, are all different, and only
// the last is above the limit.
func TestPropertyGen_KeyNamesSpanTheKeyLimit(t *testing.T) {
	t.Parallel()
	for _, limit := range []uint32{8, 64, DefaultMaxKeySize} {
		keys := propKeyNames(limit)
		seen := map[string]bool{}
		for i, k := range keys {
			assert.False(t, seen[k], "key %d repeats", i)
			seen[k] = true
			assert.Equal(t, i == len(keys)-1, len(k) > int(limit), "only the last key is above %d", limit)
		}
		assert.Len(t, keys[0], 1)
		assert.Len(t, keys[len(keys)-1], int(limit)+1)
	}
}
