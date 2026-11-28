package goanalyze

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"
)

// Exit codes: findings and load or usage errors, as `agents lint` reads them.
const (
	ExitFindings = 1
	ExitError    = 2
)

// Finding is one JSON line; the shape matches the harness inspect.Finding.
type Finding struct {
	Path    string `json:"path,omitempty"`
	Line    int    `json:"line,omitempty"`
	Tool    string `json:"tool"`
	Rule    string `json:"rule,omitempty"`
	Message string `json:"message"`
	col     int
	file    string
}

// Main loads the package patterns with their tests, runs the analyzers and prints the kept findings as JSON lines.
func Main(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "-") }) {
		fmt.Fprintln(stderr, "usage: goanalyze <package pattern>...")
		return ExitError
	}
	found, err := run(args)
	if err != nil {
		fmt.Fprintln(stderr, "goanalyze:", err)
		return ExitError
	}
	enc := json.NewEncoder(stdout)
	for _, f := range found {
		if err := enc.Encode(f); err != nil {
			fmt.Fprintln(stderr, "goanalyze:", err)
			return ExitError
		}
	}
	if len(found) > 0 {
		return ExitFindings
	}
	return 0
}

func run(patterns []string) ([]Finding, error) {
	table, err := suites()
	if err != nil {
		return nil, err
	}
	pkgs, err := load(patterns)
	if err != nil {
		return nil, err
	}
	var all []*analysis.Analyzer
	for _, s := range table {
		all = append(all, s.analyzers...)
	}
	graph, err := checker.Analyze(all, pkgs, nil)
	if err != nil {
		return nil, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	return collect(graph, table, cwd)
}

// load returns the root packages: each package's test variant replaces it, and test mains are dropped.
func load(patterns []string) ([]*packages.Package, error) {
	pkgs, err := packages.Load(&packages.Config{Mode: packages.LoadAllSyntax, Tests: true}, patterns...)
	if err != nil {
		return nil, err
	}
	var msgs []string
	packages.Visit(pkgs, nil, func(p *packages.Package) {
		for _, e := range p.Errors {
			msgs = append(msgs, e.Error())
		}
	})
	if len(msgs) > 0 {
		return nil, errors.New(strings.Join(slices.Compact(msgs), "\n"))
	}
	ids := map[string]bool{}
	for _, p := range pkgs {
		ids[p.ID] = true
	}
	return slices.DeleteFunc(pkgs, func(p *packages.Package) bool {
		return strings.HasSuffix(p.ID, ".test") || ids[p.ID+" ["+p.PkgPath+".test]"]
	}), nil
}

// collect names each analyzer's linter, then filters the root diagnostics into findings.
func collect(graph *checker.Graph, table []suite, cwd string) ([]Finding, error) {
	tools := map[*analysis.Analyzer]suite{}
	for _, s := range table {
		for _, a := range s.analyzers {
			tools[a] = s
		}
	}
	return filter(graph, tools, cwd)
}

// filter skips generated files, applies the exclusions and directives, and merges duplicates.
func filter(graph *checker.Graph, tools map[*analysis.Analyzer]suite, cwd string) ([]Finding, error) {
	src, seen, generated := sources{}, map[Finding]bool{}, generatedFiles(graph)
	var out []Finding
	for _, act := range graph.Roots {
		if act.Err != nil {
			return nil, fmt.Errorf("%s on %s: %w", act.Analyzer.Name, act.Package.PkgPath, act.Err)
		}
		for _, d := range act.Diagnostics {
			f := finding(act, d, tools[act.Analyzer], cwd)
			if f.file == "" || generated[f.file] || seen[f] || !src.keep(f) {
				continue
			}
			seen[f] = true
			out = append(out, f)
		}
	}
	slices.SortFunc(out, func(a, b Finding) int {
		return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Line, b.Line), cmp.Compare(a.Tool, b.Tool),
			cmp.Compare(a.col, b.col), cmp.Compare(a.Rule, b.Rule))
	})
	// golangci's issues.uniq-by-line (default true) keeps one finding per line; assumed first by linter name.
	return slices.CompactFunc(out, func(a, b Finding) bool { return a.Path == b.Path && a.Line == b.Line }), nil
}

func finding(act *checker.Action, d analysis.Diagnostic, s suite, cwd string) Finding {
	pos := act.Package.Fset.Position(d.Pos)
	f := Finding{Line: pos.Line, Tool: s.tool, Message: d.Message, col: pos.Column, file: pos.Filename}
	if s.ruleIsID {
		f.Rule = act.Analyzer.Name
	}
	f.Path = filepath.ToSlash(pos.Filename)
	if rel, err := filepath.Rel(cwd, pos.Filename); err == nil && !strings.HasPrefix(rel, "..") {
		f.Path = filepath.ToSlash(rel)
	}
	return f
}

// generatedFiles are the root files marked `Code generated … DO NOT EDIT.`, which golangci skips by default.
func generatedFiles(graph *checker.Graph) map[string]bool {
	out := map[string]bool{}
	for _, act := range graph.Roots {
		for _, f := range act.Package.Syntax {
			if ast.IsGenerated(f) {
				out[act.Package.Fset.File(f.Pos()).Name()] = true
			}
		}
	}
	return out
}
