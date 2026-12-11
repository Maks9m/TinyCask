package storage

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFileName_Format(t *testing.T) {
	t.Parallel()
	iv := Interval{Lo: 3, Hi: 5}
	assert.Equal(t, "seg_0000000007.data", SegmentName(7))
	assert.Equal(t, "compact_0000000003_0000000005_0000000042.data", CompactName(iv, 42))
	assert.Equal(t, "compact_0000000003_0000000005_0000000042.tmp", CompactTmpName(iv, 42))
	assert.Equal(t, "compact_0000000003_0000000005_0000000042.hint", HintName(iv, 42))
	assert.Equal(t, "compact_0000000003_0000000005_0000000042.hint.tmp", HintTmpName(iv, 42))
	assert.Equal(t, "seg_0000000007.hint", SegmentHintName(7))
	assert.Equal(t, "seg_0000000007.hint.tmp", SegmentHintTmpName(7))
	assert.Equal(t, "seg_4294967295.data", SegmentName(math.MaxUint32))
	assert.Equal(t, "seg_0000000000.data", SegmentName(0))
	assert.Empty(t, FileName{Kind: 0, ID: 1}.String(), "unknown kind has no name")
}

// TestFileName_Interval: a segment occupies [ID, ID], a compaction file
// the interval in its name (DD 2.1, Storage item 8).
func TestFileName_Interval(t *testing.T) {
	t.Parallel()
	for _, k := range []FileKind{KindSegment, KindSegmentHint, KindSegmentHintTmp} {
		assert.Equal(t, Interval{Lo: 7, Hi: 7}, FileName{Kind: k, ID: 7}.Interval(), "%v", k)
	}
	out := CompactFile(Interval{Lo: 3, Hi: 5}, 9)
	for _, k := range []FileKind{KindCompact, KindCompactTmp, KindHint, KindHintTmp} {
		assert.Equal(t, Interval{Lo: 3, Hi: 5}, out.WithKind(k).Interval(), "%v", k)
		assert.Equal(t, uint32(9), out.WithKind(k).ID)
	}
}

func TestInterval_Relations(t *testing.T) {
	t.Parallel()
	a := Interval{Lo: 3, Hi: 5}
	cases := []struct {
		name               string
		b                  Interval
		contains, overlaps bool
	}{
		{"equal", Interval{3, 5}, true, true},
		{"inside", Interval{4, 4}, true, true},
		{"left edge", Interval{3, 3}, true, true},
		{"right edge", Interval{5, 5}, true, true},
		{"partial left", Interval{1, 3}, false, true},
		{"partial right", Interval{5, 8}, false, true},
		{"around", Interval{2, 6}, false, true},
		{"before", Interval{1, 2}, false, false},
		{"after", Interval{6, 9}, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, c.contains, a.Contains(c.b), "contains")
			assert.Equal(t, c.overlaps, a.Overlaps(c.b), "overlaps")
			assert.Equal(t, c.overlaps, c.b.Overlaps(a), "overlaps is symmetric")
		})
	}
	assert.Equal(t, Interval{1, 9}, Interval{4, 9}.Union(Interval{1, 2}))
	assert.Equal(t, "[3, 5]", a.String())
}

// TestFileName_RoundTrip (DD 2.1, Storage items 4 and 8): every segment and
// interval name parses back to the same FileName.
func TestFileName_RoundTrip(t *testing.T) {
	t.Parallel()
	ids := []uint32{0, 1, 9, 10, 123456789, math.MaxUint32 - 1, math.MaxUint32}
	for _, kind := range []FileKind{KindSegment, KindSegmentHint, KindSegmentHintTmp} {
		for _, id := range ids {
			want := FileName{Kind: kind, ID: id}
			got, ok, err := ParseFileName(want.String())
			require.NoError(t, err, want.String())
			require.True(t, ok, want.String())
			assert.Equal(t, want, got)
		}
	}
	intervals := []FileName{
		{ID: 1, Lo: 0, Hi: 0},
		{ID: 9, Lo: 3, Hi: 5},
		{ID: 10, Lo: 9, Hi: 9},
		{ID: math.MaxUint32, Lo: 0, Hi: math.MaxUint32 - 1},
		{ID: math.MaxUint32, Lo: math.MaxUint32 - 1, Hi: math.MaxUint32 - 1},
	}
	for _, kind := range []FileKind{KindCompact, KindCompactTmp, KindHint, KindHintTmp} {
		for _, n := range intervals {
			want := n.WithKind(kind)
			got, ok, err := ParseFileName(want.String())
			require.NoError(t, err, want.String())
			require.True(t, ok, want.String())
			assert.Equal(t, want, got)
		}
	}
}

func TestParseFileName_IgnoresUnknownNames(t *testing.T) {
	t.Parallel()
	for _, name := range []string{
		"",
		"LOCK",
		"seg_0000000001",
		"seg_0000000001.dat",
		"seg_0000000001.data.bak",
		"seg_0000000001.tmp",
		"xseg_0000000001.data",
		"seg-0000000001.data",
		"SEG_0000000001.data",
		"compact_0000000001_0000000002_0000000003.tmp~",
		"compact_0000000001_0000000002_0000000003.TMP",
		"compact_0000000001_0000000002_0000000003.hint~",
		"compact_0000000001_0000000002_0000000003.hint.bak",
		"compact_0000000001_0000000002_0000000003.HINT",
		"seg_0000000001.hint~",
		"seg_0000000001.hint.bak",
		"seg_0000000001.HINT",
		".seg_0000000001.data",
		"0000000001.data",
	} {
		got, ok, err := ParseFileName(name)
		require.NoError(t, err, "%q", name)
		assert.False(t, ok, "%q", name)
		assert.Zero(t, got, "%q", name)
	}
}

// TestParseFileName_RejectsMalformed: a name that matches a pattern but
// has a bad number, breaks lo ≤ hi < id, or uses the retired v1.2 form
// compact_<id>.* makes the directory untrustworthy (DD 2.1, Storage item 5).
func TestParseFileName_RejectsMalformed(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ why, name string }{
		{"empty id", "seg_.data"},
		{"short id", "seg_1.data"},
		{"9 digits", "seg_000000001.data"},
		{"11 digits", "seg_00000000001.data"},
		{"non-digit", "seg_000000000a.data"},
		{"plus sign", "seg_+000000001.data"},
		{"minus sign", "seg_-000000001.data"},
		{"space", "seg_ 000000001.data"},
		{"above MaxUint32", "seg_4294967296.data"},
		{"far above MaxUint32", "seg_9999999999.data"},
		{"v1.2 output", "compact_0000000012.data"},
		{"v1.2 tmp", "compact_0000000012.tmp"},
		{"v1.2 hint", "compact_0000000012.hint"},
		{"v1.2 hint tmp", "compact_0000000012.hint.tmp"},
		{"two numbers", "compact_0000000001_0000000003.data"},
		{"four numbers", "compact_0000000001_0000000002_0000000003_0000000004.data"},
		{"short lo", "compact_1_0000000002_0000000003.data"},
		{"bad hi", "compact_0000000001_000000000x_0000000003.tmp"},
		{"big id", "compact_0000000001_0000000002_4294967296.hint"},
		{"empty part", "compact_0000000001__0000000003.data"},
		{"lo above hi", "compact_0000000005_0000000003_0000000009.data"},
		{"hi equals id", "compact_0000000003_0000000009_0000000009.data"},
		{"hi above id", "compact_0000000003_0000000010_0000000009.hint"},
		{"id zero", "compact_0000000000_0000000000_0000000000.tmp"},
		{"hint of a data name", "compact_0000000001_0000000002_0000000003.data.hint"},
		{"segment hint of a data name", "seg_0000000001.data.hint"},
		{"short segment hint number", "seg_1.hint"},
		{"segment hint tmp above uint32", "seg_4294967296.hint.tmp"},
	} {
		got, ok, err := ParseFileName(c.name)
		require.ErrorIs(t, err, ErrBadFileName, "%s: %q", c.why, c.name)
		assert.Contains(t, err.Error(), c.name)
		assert.False(t, ok, "%s", c.why)
		assert.Zero(t, got, "%s", c.why)
	}
}

func TestFileName_Readable(t *testing.T) {
	t.Parallel()
	assert.True(t, FileName{Kind: KindSegment}.Readable())
	assert.True(t, FileName{Kind: KindCompact}.Readable())
	assert.False(t, FileName{Kind: KindCompactTmp}.Readable())
	assert.False(t, FileName{Kind: KindHint}.Readable(), "a hint is never a source of data (DD 2.2.2)")
	assert.False(t, FileName{Kind: KindHintTmp}.Readable())
	assert.False(t, FileName{Kind: KindSegmentHint}.Readable(), "a hint is never a source of data (DD 2.2.2)")
	assert.False(t, FileName{Kind: KindSegmentHintTmp}.Readable())
	assert.False(t, FileName{}.Readable())
}

// TestFileName_HintMapping: a data file and its hint name each other, the
// segment hint seg_<id>.hint of DD 2.2.3 and the output hint of DD 2.2.2.
func TestFileName_HintMapping(t *testing.T) {
	t.Parallel()
	cases := []struct {
		data, hint, tmp FileName
	}{
		{
			FileName{Kind: KindSegment, ID: 7},
			FileName{Kind: KindSegmentHint, ID: 7},
			FileName{Kind: KindSegmentHintTmp, ID: 7},
		},
		{
			CompactFile(Interval{Lo: 3, Hi: 5}, 9),
			CompactFile(Interval{Lo: 3, Hi: 5}, 9).WithKind(KindHint),
			CompactFile(Interval{Lo: 3, Hi: 5}, 9).WithKind(KindHintTmp),
		},
	}
	for _, c := range cases {
		hint, ok := c.data.Hint()
		require.True(t, ok, "%s", c.data)
		assert.Equal(t, c.hint, hint)
		tmp, ok := c.data.HintTmp()
		require.True(t, ok, "%s", c.data)
		assert.Equal(t, c.tmp, tmp)
		data, ok := c.hint.DataFile()
		require.True(t, ok, "%s", c.hint)
		assert.Equal(t, c.data, data)
		assert.True(t, c.hint.IsHint())
		assert.False(t, c.hint.IsTmp())
		assert.True(t, c.tmp.IsTmp())
		assert.False(t, c.tmp.IsHint())
		assert.False(t, c.data.IsHint())
		assert.False(t, c.data.IsTmp())
	}
	for _, k := range []FileKind{KindCompactTmp, KindHint, KindHintTmp, KindSegmentHint, KindSegmentHintTmp} {
		n := FileName{Kind: k, ID: 9, Lo: 3, Hi: 5}
		_, ok := n.Hint()
		assert.False(t, ok, "%v has no hint", k)
		_, ok = n.HintTmp()
		assert.False(t, ok, "%v has no hint tmp", k)
	}
	for _, k := range []FileKind{KindSegment, KindCompact, KindCompactTmp, KindHintTmp, KindSegmentHintTmp} {
		_, ok := FileName{Kind: k, ID: 9, Lo: 3, Hi: 5}.DataFile()
		assert.False(t, ok, "%v is not a finished hint", k)
	}
	assert.True(t, FileName{Kind: KindCompactTmp}.IsTmp())
}

func TestFileKind_String(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "segment", KindSegment.String())
	assert.Equal(t, "compact", KindCompact.String())
	assert.Equal(t, "compact-tmp", KindCompactTmp.String())
	assert.Equal(t, "hint", KindHint.String())
	assert.Equal(t, "hint-tmp", KindHintTmp.String())
	assert.Equal(t, "segment-hint", KindSegmentHint.String())
	assert.Equal(t, "segment-hint-tmp", KindSegmentHintTmp.String())
	assert.Equal(t, "FileKind(9)", FileKind(9).String())
}
