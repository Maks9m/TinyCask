package storage

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// FileKind is the type of a data-directory file (ARCHITECTURE §3.3).
type FileKind uint8

const (
	// KindSegment is a regular segment, seg_<id>.data.
	KindSegment FileKind = iota + 1
	// KindCompact is a finished compaction output, compact_<lo>_<hi>_<id>.data.
	// It supersedes every data file with a lower ID whose interval lies
	// inside [lo, hi] (DD 2.4.2).
	KindCompact
	// KindCompactTmp is an unfinished compaction output; recovery deletes it.
	KindCompactTmp
	// KindHint is the hint file of the output with the same base name
	// (DD 2.2.2). It holds no records and is never a source of data.
	KindHint
	// KindHintTmp is an unfinished hint; recovery deletes it.
	KindHintTmp
	// KindSegmentHint is the hint file seg_<id>.hint of the sealed segment
	// seg_<id>.data (DD 2.2.3). Like KindHint it is never a source of data.
	KindSegmentHint
	// KindSegmentHintTmp is an unfinished segment hint; recovery deletes it.
	KindSegmentHintTmp
)

// idDigits is the zero-padded width of every number in a name: enough for
// any uint32.
const idDigits = 10

// compactNumbers is how many numbers a compaction name holds: lo, hi, id.
const compactNumbers = 3

type fileNamePattern struct {
	kind           FileKind
	prefix, suffix string
}

// fileNamePatterns is a function, not a var, to avoid mutable package state
// (ARCHITECTURE §2, R-STATE).
// KindHintTmp comes before KindCompactTmp: both end in ".tmp", and a hint
// tmp would otherwise parse as a compact tmp with a malformed number.
func fileNamePatterns() [7]fileNamePattern {
	return [...]fileNamePattern{
		{KindSegment, "seg_", ".data"},
		{KindSegmentHintTmp, "seg_", ".hint.tmp"},
		{KindSegmentHint, "seg_", ".hint"},
		{KindCompact, "compact_", ".data"},
		{KindHintTmp, "compact_", ".hint.tmp"},
		{KindCompactTmp, "compact_", ".tmp"},
		{KindHint, "compact_", ".hint"},
	}
}

// String returns the kind's name for logs.
func (k FileKind) String() string {
	switch k {
	case KindSegment:
		return "segment"
	case KindCompact:
		return "compact"
	case KindCompactTmp:
		return "compact-tmp"
	case KindHint:
		return "hint"
	case KindHintTmp:
		return "hint-tmp"
	case KindSegmentHint:
		return "segment-hint"
	case KindSegmentHintTmp:
		return "segment-hint-tmp"
	}
	return "FileKind(" + strconv.Itoa(int(k)) + ")"
}

// isCompaction reports whether names of kind k carry an interval.
func (k FileKind) isCompaction() bool {
	return k == KindCompact || k == KindCompactTmp || k == KindHint || k == KindHintTmp
}

// Interval is the closed range [Lo, Hi] of positions a data file occupies
// in replay order (DD 2.1, Storage item 8).
type Interval struct {
	Lo, Hi uint32
}

// Contains reports whether o lies inside i.
func (i Interval) Contains(o Interval) bool { return i.Lo <= o.Lo && o.Hi <= i.Hi }

// Overlaps reports whether i and o share a position.
func (i Interval) Overlaps(o Interval) bool { return i.Lo <= o.Hi && o.Lo <= i.Hi }

// Union returns the smallest interval holding both i and o.
func (i Interval) Union(o Interval) Interval {
	return Interval{Lo: min(i.Lo, o.Lo), Hi: max(i.Hi, o.Hi)}
}

// String renders i as [lo, hi] for logs.
func (i Interval) String() string { return fmt.Sprintf("[%d, %d]", i.Lo, i.Hi) }

// FileName identifies one data-directory file. Lo and Hi are set only for
// the compaction kinds; read a file's interval through Interval.
type FileName struct {
	Kind   FileKind
	ID     uint32
	Lo, Hi uint32
}

// Interval returns the file's interval: [ID, ID] for a segment and its
// hint files, [Lo, Hi] for a compaction file (DD 2.1, Storage item 8). It
// is the one place that derives it (ARCHITECTURE §3.3).
func (n FileName) Interval() Interval {
	if !n.Kind.isCompaction() {
		return Interval{Lo: n.ID, Hi: n.ID}
	}
	return Interval{Lo: n.Lo, Hi: n.Hi}
}

// WithKind returns the file of kind k with the same numbers: the hint of an
// output, the .tmp it is written as, and so on.
func (n FileName) WithKind(k FileKind) FileName {
	n.Kind = k
	return n
}

// String returns the base name, e.g. seg_0000000007.data or
// compact_0000000003_0000000005_0000000009.data ("" for an unknown kind).
func (n FileName) String() string {
	for _, p := range fileNamePatterns() {
		if p.kind != n.Kind {
			continue
		}
		if n.Kind.isCompaction() {
			return fmt.Sprintf("%s%0*d_%0*d_%0*d%s", p.prefix, idDigits, n.Lo, idDigits, n.Hi, idDigits, n.ID, p.suffix)
		}
		return fmt.Sprintf("%s%0*d%s", p.prefix, idDigits, n.ID, p.suffix)
	}
	return ""
}

// IsHint reports whether n is a finished hint file of either kind.
func (n FileName) IsHint() bool { return n.Kind == KindHint || n.Kind == KindSegmentHint }

// IsTmp reports whether n is an unfinished file that recovery deletes
// (DD 2.4.2).
func (n FileName) IsTmp() bool {
	return n.Kind == KindCompactTmp || n.Kind == KindHintTmp || n.Kind == KindSegmentHintTmp
}

// Hint returns the hint file of data file n: seg_<id>.hint for a segment
// (DD 2.2.3), compact_<lo>_<hi>_<id>.hint for an output (DD 2.2.2). ok is
// false for any other kind.
func (n FileName) Hint() (hint FileName, ok bool) {
	switch n.Kind {
	case KindSegment:
		return n.WithKind(KindSegmentHint), true
	case KindCompact:
		return n.WithKind(KindHint), true
	}
	return FileName{}, false
}

// HintTmp returns the name data file n's hint is written under before its
// rename (DD 2.2.3.3, DD 2.5.4). ok is false for a kind without a hint.
func (n FileName) HintTmp() (tmp FileName, ok bool) {
	switch n.Kind {
	case KindSegment:
		return n.WithKind(KindSegmentHintTmp), true
	case KindCompact:
		return n.WithKind(KindHintTmp), true
	}
	return FileName{}, false
}

// DataFile returns the data file hint n describes. ok is false unless n is
// a finished hint.
func (n FileName) DataFile() (data FileName, ok bool) {
	switch n.Kind {
	case KindSegmentHint:
		return n.WithKind(KindSegment), true
	case KindHint:
		return n.WithKind(KindCompact), true
	}
	return FileName{}, false
}

// Readable reports whether the file holds servable records (segment or compact).
func (n FileName) Readable() bool {
	return n.Kind == KindSegment || n.Kind == KindCompact
}

// SegmentName returns seg_<id>.data.
func SegmentName(id uint32) string { return FileName{Kind: KindSegment, ID: id}.String() }

// SegmentHintName returns seg_<id>.hint (DD 2.2.3).
func SegmentHintName(id uint32) string { return FileName{Kind: KindSegmentHint, ID: id}.String() }

// SegmentHintTmpName returns seg_<id>.hint.tmp (DD 2.2.3).
func SegmentHintTmpName(id uint32) string {
	return FileName{Kind: KindSegmentHintTmp, ID: id}.String()
}

// CompactFile returns the output compact_<lo>_<hi>_<id>.data of a window
// that occupied iv.
func CompactFile(iv Interval, id uint32) FileName {
	return FileName{Kind: KindCompact, ID: id, Lo: iv.Lo, Hi: iv.Hi}
}

// CompactName returns compact_<lo>_<hi>_<id>.data.
func CompactName(iv Interval, id uint32) string { return CompactFile(iv, id).String() }

// CompactTmpName returns compact_<lo>_<hi>_<id>.tmp.
func CompactTmpName(iv Interval, id uint32) string {
	return CompactFile(iv, id).WithKind(KindCompactTmp).String()
}

// HintName returns compact_<lo>_<hi>_<id>.hint.
func HintName(iv Interval, id uint32) string {
	return CompactFile(iv, id).WithKind(KindHint).String()
}

// HintTmpName returns compact_<lo>_<hi>_<id>.hint.tmp.
func HintTmpName(iv Interval, id uint32) string {
	return CompactFile(iv, id).WithKind(KindHintTmp).String()
}

// ParseFileName parses a base name from the data directory. A non-data name
// (e.g. LOCK) gives ok=false, err=nil, and is ignored. A data-file pattern
// with a malformed number, a compaction name that breaks lo ≤ hi < id, or
// the retired compact_<id>.* form gives ErrBadFileName (DD 2.1, Storage
// item 5).
func ParseFileName(base string) (name FileName, ok bool, err error) {
	for _, p := range fileNamePatterns() {
		digits, found := strings.CutPrefix(base, p.prefix)
		if !found {
			continue
		}
		if digits, found = strings.CutSuffix(digits, p.suffix); !found {
			continue
		}
		name, err := parseNumbers(p.kind, digits)
		if err != nil {
			return FileName{}, false, fmt.Errorf("%w: %q: %w", ErrBadFileName, base, err)
		}
		return name, true, nil
	}
	return FileName{}, false, nil
}

// parseNumbers parses the part between prefix and suffix: one ID for a
// segment, lo_hi_id for a compaction file.
func parseNumbers(kind FileKind, s string) (FileName, error) {
	if !kind.isCompaction() {
		id, err := parseID(s)
		return FileName{Kind: kind, ID: id}, err
	}
	parts := strings.Split(s, "_")
	if len(parts) != compactNumbers {
		return FileName{}, fmt.Errorf("%q holds %d numbers, want lo_hi_id", s, len(parts))
	}
	var nums [compactNumbers]uint32
	for i, part := range parts {
		v, err := parseID(part)
		if err != nil {
			return FileName{}, err
		}
		nums[i] = v
	}
	n := FileName{Kind: kind, Lo: nums[0], Hi: nums[1], ID: nums[2]}
	if n.Lo > n.Hi || n.Hi >= n.ID {
		return FileName{}, fmt.Errorf("lo %d, hi %d, id %d break lo <= hi < id", n.Lo, n.Hi, n.ID)
	}
	return n, nil
}

// parseID accepts exactly idDigits digits that fit in a uint32.
func parseID(s string) (uint32, error) {
	if len(s) != idDigits {
		return 0, fmt.Errorf("number %q has %d characters, want %d digits", s, len(s), idDigits)
	}
	var v uint64
	for i := range len(s) {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("number %q has a non-digit at position %d", s, i)
		}
		v = v*10 + uint64(c-'0')
	}
	if v > math.MaxUint32 {
		return 0, fmt.Errorf("number %s is larger than %d", s, uint64(math.MaxUint32))
	}
	return uint32(v), nil
}
