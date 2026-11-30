package goanalyze

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"slices"
	"strings"
)

// exclusion drops a finding when every set field matches; an empty linters list matches every tool.
type exclusion struct {
	path, text, source *regexp.Regexp
	linters            []string
}

// exclusions are the retired .golangci.yml linters.exclusions: paths first, then rules in file order.
var exclusions = []exclusion{
	{path: regexp.MustCompile(`^memory/`)}, // exclusions.paths[0]
	{path: regexp.MustCompile(`^state/`)},  // exclusions.paths[1]
	{path: regexp.MustCompile(`(^|/)internal/platform/(proc|hosttest)/|_test\.go$`), linters: []string{"forbidigo"}}, // rules[0]
	{path: regexp.MustCompile(`_test\.go`), linters: []string{"gocognit"}},                                           // rules[1]
	{path: regexp.MustCompile(`_test\.go`), linters: []string{"errcheck", "noctx", "bodyclose"}},                     // rules[2]
	{text: regexp.MustCompile(`Error return value of .fmt\.Fprint`), linters: []string{"errcheck"}},                  // rules[3]
	{source: regexp.MustCompile(`^\s*defer .*\.Close\(\)`), linters: []string{"errcheck"}},                           // rules[4]
}

func (e exclusion) matches(f Finding, src string) bool {
	return (len(e.linters) == 0 || slices.Contains(e.linters, f.Tool)) &&
		(e.path == nil || e.path.MatchString(f.Path)) &&
		(e.text == nil || e.text.MatchString(f.Message)) &&
		(e.source == nil || e.source.MatchString(src))
}

// reDirective is golangci's suppression comment: two slashes, no space, then nolint and an optional linter list.
var reDirective = regexp.MustCompile(`/{2}nolint(?::([\w,-]+))?\b`)

// sources caches file lines for the source rule and directive lookups; files are read once per run.
type sources map[string][]string

func (s sources) line(path string, n int) string {
	lines, ok := s[path]
	if !ok {
		data, _ := os.ReadFile(path) // an unreadable file keeps every finding: no line matches
		lines = strings.Split(string(data), "\n")
		s[path] = lines
	}
	if n < 1 || n > len(lines) {
		return ""
	}
	return lines[n-1]
}

// keep applies the exclusions and directives, read like golangci: on the finding's line, or alone on the line above.
func (s sources) keep(f Finding) bool {
	src := s.line(f.file, f.Line)
	if slices.ContainsFunc(exclusions, func(e exclusion) bool { return e.matches(f, src) }) {
		return false
	}
	if covers(reDirective.FindStringSubmatch(src), f.Tool) {
		return false
	}
	above := strings.TrimSpace(s.line(f.file, f.Line-1))
	m := reDirective.FindStringSubmatchIndex(above)
	return m == nil || m[0] != 0 || !covers(reDirective.FindStringSubmatch(above), f.Tool)
}

// generated caches which files are marked `Code generated … DO NOT EDIT.`, which golangci skips by default.
type generated map[string]bool

func (g generated) is(path string) bool {
	v, ok := g[path]
	if !ok {
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.PackageClauseOnly|parser.ParseComments)
		v = err == nil && ast.IsGenerated(f)
		g[path] = v
	}
	return v
}

// covers reports whether a directive match names tool; one with no list covers every tool.
func covers(m []string, tool string) bool {
	if m == nil {
		return false
	}
	names := strings.Split(m[1], ",")
	return m[1] == "" || slices.Contains(names, tool) || slices.Contains(names, "all")
}
