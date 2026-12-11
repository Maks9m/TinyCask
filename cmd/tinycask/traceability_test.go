package main

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The traceability table of DD 3.6 is derived from the tests themselves:
// each row is one clause and every test or fuzz target whose doc comment
// names it. These tests rebuild the table and compare it with the design
// doc, so a renamed test or a new citation cannot leave the doc stale.

const (
	designDoc = "../../docs/design-doc.md"
	repoRoot  = "../.."
)

// clauseRef is a design doc clause as tests cite it: "DD 2.4.4".
var clauseRef = regexp.MustCompile(`DD (\d+(?:\.\d+)+)`)

// citations maps each clause to the tests whose doc comment cites it, as
// "pkg.TestName", over every _test.go file under internal/ and cmd/.
func citations(t *testing.T) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, top := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(repoRoot, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, "_test.go") {
				return err
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ParseComments|parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Recv != nil || fn.Doc == nil || !isTestName(fn.Name.Name) {
					continue
				}
				name := file.Name.Name + "." + fn.Name.Name
				for _, m := range clauseRef.FindAllStringSubmatch(fn.Doc.Text(), -1) {
					if !slices.Contains(out[m[1]], name) {
						out[m[1]] = append(out[m[1]], name)
					}
				}
			}
			return nil
		})
		require.NoError(t, err)
	}
	return out
}

func isTestName(name string) bool {
	return strings.HasPrefix(name, "Test") || strings.HasPrefix(name, "Fuzz")
}

// compareClauses orders "2.10" after "2.9" and "2.4" before "2.4.1". Each
// part is digits without leading zeros (the clause pattern), so a shorter
// part is the smaller number and equal lengths compare as text.
func compareClauses(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := range min(len(as), len(bs)) {
		if c := cmp.Or(cmp.Compare(len(as[i]), len(bs[i])), strings.Compare(as[i], bs[i])); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(as), len(bs))
}

// traceabilityTable renders citations as the Markdown rows of DD 3.6.
func traceabilityTable(cites map[string][]string) string {
	var b strings.Builder
	b.WriteString("| Правило | Тести |\n| --- | --- |\n")
	for _, clause := range slices.SortedFunc(maps.Keys(cites), compareClauses) {
		tests := slices.Sorted(slices.Values(cites[clause]))
		for i, name := range tests {
			tests[i] = "`" + name + "`"
		}
		fmt.Fprintf(&b, "| %s | %s |\n", clause, strings.Join(tests, ", "))
	}
	return b.String()
}

// docTraceabilityTable returns the table rows of DD 3.6 as written.
func docTraceabilityTable(t *testing.T) string {
	t.Helper()
	doc, err := os.ReadFile(designDoc)
	require.NoError(t, err)
	_, section, ok := strings.Cut(string(doc), "\n### 3.6.")
	require.True(t, ok, "the design doc has no section 3.6")
	section, _, _ = strings.Cut(section, "\n## ")
	var rows strings.Builder
	for line := range strings.Lines(section) {
		if strings.HasPrefix(line, "| ") {
			rows.WriteString(line)
		}
	}
	return rows.String()
}

// DD 3.6: the design doc's traceability table is exactly the table the
// tests' doc comments give. On a mismatch the log holds the table to paste.
func TestDocs_TraceabilityTableMatchesTests(t *testing.T) {
	t.Parallel()
	want := traceabilityTable(citations(t))
	if !assert.Equal(t, want, docTraceabilityTable(t), "DD 3.6 differs from the clauses the tests cite") {
		t.Logf("the table DD 3.6 should hold:\n%s", want)
	}
}

// The table builder itself: clauses in numeric order, tests sorted and
// listed once, and only doc comments of Test and Fuzz functions count.
func TestDocs_TraceabilityTableOrder(t *testing.T) {
	t.Parallel()
	got := traceabilityTable(map[string][]string{
		"2.10":  {"engine.TestB"},
		"2.4.1": {"storage.TestZ", "engine.TestA"},
		"2.4":   {"engine.TestA"},
		"2.9":   {"server.FuzzX"},
	})
	assert.Equal(t, "| Правило | Тести |\n| --- | --- |\n"+
		"| 2.4 | `engine.TestA` |\n"+
		"| 2.4.1 | `engine.TestA`, `storage.TestZ` |\n"+
		"| 2.9 | `server.FuzzX` |\n"+
		"| 2.10 | `engine.TestB` |\n", got)

	cites := citations(t)
	assert.Contains(t, cites["3.6"], "main.TestDocs_TraceabilityTableMatchesTests", "this file's own test is found")
	assert.NotContains(t, cites["3.6"], "main.isTestName", "helpers do not count")
	for clause, tests := range cites {
		assert.Equal(t, len(tests), len(slices.Compact(slices.Sorted(slices.Values(tests)))), "%s lists a test twice", clause)
	}
}
