// Package goanalyze runs the Go analyzers the harness .golangci.yml enables, without golangci-lint.
package goanalyze

import (
	"bufio"
	"cmp"
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"slices"
	"strings"

	"github.com/ashanbrown/forbidigo/v2/forbidigo"
	"github.com/catenacyber/perfsprint/analyzer"
	"github.com/gordonklaus/ineffassign/pkg/ineffassign"
	"github.com/kisielk/errcheck/errcheck"
	"github.com/sonatard/noctx"
	"github.com/timakin/bodyclose/passes/bodyclose"
	"github.com/uudashr/gocognit"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/modernize"
	"honnef.co/go/tools/analysis/lint"
	"honnef.co/go/tools/quickfix"
	"honnef.co/go/tools/simple"
	"honnef.co/go/tools/staticcheck"
	"honnef.co/go/tools/stylecheck"
	"honnef.co/go/tools/unused"
)

// Linters are the .golangci.yml `linters.enable` names this package runs; ConfigDrift compares the two.
var Linters = []string{"staticcheck", "unused", "errcheck", "ineffassign", "bodyclose", "noctx", "gocognit",
	"perfsprint", "modernize", "forbidigo"}

// staticcheckOff mirrors golangci-lint v2's staticcheck `checks` default: all, minus these six.
var staticcheckOff = []string{"ST1000", "ST1003", "ST1016", "ST1020", "ST1021", "ST1022"}

// forbidPattern mirrors .golangci.yml linters.settings.forbidigo.forbid[0].
const forbidPattern = `{p: '^os\.(Setenv|Unsetenv|Clearenv|Chdir)$', pkg: '^os$', msg: 'use internal/proc: process-wide state has one home'}`

// gocognitOver is golangci's min-complexity 30; both report complexity > 30 (checked live on 29, 30 and 31).
const gocognitOver = "30"

var forbid = &analysis.Analyzer{Name: "forbidigo", Doc: "forbids identifiers", Run: runForbid}

// errcheckGolangci reports errcheck's result in golangci's wording, which the exclusion text regex matches.
var errcheckGolangci = &analysis.Analyzer{Name: "errcheck", Doc: "unchecked errors", Run: runErrcheck,
	Requires: []*analysis.Analyzer{errcheck.Analyzer}}

// unusedReport turns unused's result into diagnostics; the analyzer itself reports none.
var unusedReport = &analysis.Analyzer{Name: "unused", Doc: "unused code", Run: runUnused,
	Requires: []*analysis.Analyzer{unused.Analyzer.Analyzer}}

// suite is one linter's analyzers; tool is the name golangci prints, rule the analyzer name when it is a check id.
type suite struct {
	tool      string
	ruleIsID  bool
	analyzers []*analysis.Analyzer
}

// suites builds the analyzer table once per run; flag values are set here so the table states the config.
func suites() ([]suite, error) {
	if err := gocognit.Analyzer.Flags.Set("over", gocognitOver); err != nil {
		return nil, err
	}
	perfsprint := analyzer.New()
	if err := perfsprint.Flags.Set("fiximports", "false"); err != nil { // golangci has no such setting and never reports it
		return nil, err
	}
	return []suite{
		{tool: "staticcheck", ruleIsID: true, analyzers: staticcheckSet()},
		{tool: "unused", analyzers: []*analysis.Analyzer{unusedReport}},
		{tool: "errcheck", analyzers: []*analysis.Analyzer{errcheckGolangci}},
		{tool: "ineffassign", analyzers: []*analysis.Analyzer{ineffassign.Analyzer}},
		{tool: "bodyclose", analyzers: []*analysis.Analyzer{bodyclose.Analyzer}},
		{tool: "noctx", analyzers: []*analysis.Analyzer{noctx.Analyzer}},
		{tool: "gocognit", analyzers: []*analysis.Analyzer{gocognit.Analyzer}},
		{tool: "perfsprint", analyzers: []*analysis.Analyzer{perfsprint}},
		{tool: "modernize", ruleIsID: true, analyzers: modernize.Suite},
		{tool: "forbidigo", analyzers: []*analysis.Analyzer{forbid}},
	}, nil
}

func staticcheckSet() []*analysis.Analyzer {
	var out []*analysis.Analyzer
	for _, set := range [][]*lint.Analyzer{staticcheck.Analyzers, simple.Analyzers, stylecheck.Analyzers, quickfix.Analyzers} {
		for _, a := range set {
			if !slices.Contains(staticcheckOff, a.Analyzer.Name) {
				out = append(out, a.Analyzer)
			}
		}
	}
	return out
}

func runForbid(pass *analysis.Pass) (any, error) {
	l, err := forbidigo.NewLinter([]string{forbidPattern}, forbidigo.OptionAnalyzeTypes(true))
	if err != nil {
		return nil, err
	}
	nodes := make([]ast.Node, 0, len(pass.Files))
	for _, f := range pass.Files {
		nodes = append(nodes, f)
	}
	issues, err := l.RunWithConfig(forbidigo.RunConfig{Fset: pass.Fset, TypesInfo: pass.TypesInfo}, nodes...)
	if err != nil {
		return nil, err
	}
	for _, i := range issues {
		pass.Report(analysis.Diagnostic{Pos: i.Pos(), Message: i.Details()})
	}
	return nil, nil
}

func runErrcheck(pass *analysis.Pass) (any, error) {
	res, _ := pass.ResultOf[errcheck.Analyzer].(errcheck.Result)
	for _, e := range res.UncheckedErrors {
		msg := "Error return value is not checked"
		if name := cmp.Or(e.SelectorName, e.FuncName); name != "" {
			msg = fmt.Sprintf("Error return value of `%s` is not checked", name)
		}
		pass.Report(analysis.Diagnostic{Pos: posOf(pass, e.Pos), Message: msg})
	}
	return nil, nil
}

func runUnused(pass *analysis.Pass) (any, error) {
	res, _ := pass.ResultOf[unused.Analyzer.Analyzer].(unused.Result)
	for _, o := range res.Unused {
		pass.Report(analysis.Diagnostic{Pos: posOf(pass, o.DisplayPosition), Message: fmt.Sprintf("%s %s is unused", o.Kind, o.Name)})
	}
	return nil, nil
}

// posOf maps a file position back to the pass's token.Pos; a file outside the pass gives NoPos.
func posOf(pass *analysis.Pass, p token.Position) token.Pos {
	for _, f := range pass.Files {
		if tf := pass.Fset.File(f.Pos()); tf != nil && tf.Name() == p.Filename && p.Offset <= tf.Size() {
			return tf.Pos(p.Offset)
		}
	}
	return token.NoPos
}

// ConfigDrift reads the config's `linters.enable` list and returns names it has that Linters lacks, and the reverse.
func ConfigDrift(config string) (missing, extra []string, err error) {
	f, err := os.Open(config)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	enabled, err := enableList(bufio.NewScanner(f))
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", config, err)
	}
	for _, n := range enabled {
		if !slices.Contains(Linters, n) {
			missing = append(missing, n)
		}
	}
	for _, n := range Linters {
		if !slices.Contains(enabled, n) {
			extra = append(extra, n)
		}
	}
	return missing, extra, nil
}

// enableList scans `linters:` then its `enable:` block of `- name` items, stopping at the first other key.
func enableList(sc *bufio.Scanner) ([]string, error) {
	var out []string
	section := ""
	for sc.Scan() {
		line := sc.Text()
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "" || strings.HasPrefix(trimmed, "#"):
		case !strings.HasPrefix(line, " "):
			section = strings.TrimSuffix(trimmed, ":")
		case section == "linters" && trimmed == "enable:":
			section = "linters.enable"
		case section == "linters.enable" && strings.HasPrefix(trimmed, "- "):
			out = append(out, strings.Trim(strings.TrimSpace(trimmed[2:]), `'"`))
		case section == "linters.enable":
			section = "linters.other"
		}
	}
	return out, sc.Err()
}
