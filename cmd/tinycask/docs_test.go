package main

import (
	"bytes"
	"flag"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// architectureDoc is ARCHITECTURE.md, seen from this package's directory.
const architectureDoc = "../../ARCHITECTURE.md"

// docFlags reads the flag table of ARCHITECTURE §12: flag name → default as
// written. A row may join two flags and their defaults with " / ".
func docFlags(t *testing.T) map[string]string {
	t.Helper()
	doc, err := os.ReadFile(architectureDoc)
	require.NoError(t, err)
	_, section, ok := strings.Cut(string(doc), "\n## 12. Configuration\n")
	require.True(t, ok, "ARCHITECTURE.md has no section 12")
	section, _, _ = strings.Cut(section, "\n## ")

	cell := regexp.MustCompile("`([^`]*)`")
	flags := map[string]string{}
	for line := range strings.Lines(section) {
		cols := strings.Split(line, "|")
		if len(cols) < 4 || !strings.HasPrefix(strings.TrimSpace(cols[1]), "`-") {
			continue
		}
		var defaults []string
		for _, m := range cell.FindAllStringSubmatch(cols[2], -1) {
			defaults = append(defaults, m[1])
		}
		names := cell.FindAllStringSubmatch(cols[1], -1)
		for i, m := range names {
			def := ""
			if len(defaults) == len(names) {
				def = defaults[i]
			} else {
				require.Empty(t, defaults, "row %q: one default per flag", line)
			}
			flags[m[1]] = def
		}
	}
	require.NotEmpty(t, flags, "no flag rows in ARCHITECTURE §12")
	return flags
}

// binaryFlags reads the flags of parseConfig from its -h output: flag name
// → default as printed ("" for none).
func binaryFlags(t *testing.T) map[string]string {
	t.Helper()
	var usage bytes.Buffer
	_, err := parseConfig([]string{"-h"}, &usage)
	require.ErrorIs(t, err, flag.ErrHelp)

	nameLine := regexp.MustCompile(`^  (-[a-z-]+)`)
	defaultOf := regexp.MustCompile(`\(default (.*)\)\s*$`)
	flags := map[string]string{}
	name := ""
	for line := range strings.Lines(usage.String()) {
		if m := nameLine.FindStringSubmatch(line); m != nil {
			name = m[1]
			flags[name] = ""
			continue
		}
		if m := defaultOf.FindStringSubmatch(line); m != nil && name != "" {
			flags[name] = strings.Trim(m[1], `"`)
		}
	}
	require.NotEmpty(t, flags, "no flags in the -h output:\n%s", usage.String())
	return flags
}

// sameDefault compares two spellings of one default: equal text, or the
// same duration ("5m" and "5m0s") or number ("0.5" and ".5").
func sameDefault(doc, bin string) bool {
	if doc == bin {
		return true
	}
	if a, err := time.ParseDuration(doc); err == nil {
		b, err := time.ParseDuration(bin)
		return err == nil && a == b
	}
	if a, err := strconv.ParseFloat(doc, 64); err == nil {
		b, err := strconv.ParseFloat(bin, 64)
		return err == nil && a == b
	}
	return false
}

// ARCHITECTURE §12 lists exactly the flags of parseConfig, each with the
// default the binary prints (DD 2.8.1: every parameter has a flag).
func TestDocs_ArchitectureFlagsMatchParseConfig(t *testing.T) {
	t.Parallel()
	doc, bin := docFlags(t), binaryFlags(t)
	for _, name := range slices.Sorted(maps.Keys(doc)) {
		def, ok := bin[name]
		if !assert.True(t, ok, "ARCHITECTURE §12 lists %s, parseConfig has no such flag", name) {
			continue
		}
		assert.True(t, sameDefault(doc[name], def),
			"%s: ARCHITECTURE §12 says default %q, the binary prints %q", name, doc[name], def)
	}
	for _, name := range slices.Sorted(maps.Keys(bin)) {
		_, ok := doc[name]
		assert.True(t, ok, "parseConfig has %s, ARCHITECTURE §12 does not list it", name)
	}
}

// The reader of the table above is checked too: a stale row (a flag the
// binary lacks, or another default) is reported.
func TestDocs_FlagComparisonFindsDrift(t *testing.T) {
	t.Parallel()
	bin := binaryFlags(t)
	assert.True(t, sameDefault("5m", bin["-idle-timeout"]))
	assert.True(t, sameDefault("256MiB", bin["-compact-max-bytes"]))
	assert.False(t, sameDefault("128MiB", bin["-compact-max-bytes"]))
	assert.False(t, sameDefault("2s", bin["-sync-interval"]))
	_, ok := bin["-no-such-flag"]
	assert.False(t, ok)
	doc := docFlags(t)
	assert.Equal(t, "1KiB", doc["-max-key-size"], "a row with two flags is split")
	assert.Equal(t, "1MiB", doc["-max-value-size"], "a row with two flags is split")
	assert.Contains(t, doc, "-version")
}
