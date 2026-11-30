package goanalyze

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/platform/proc"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/analysis/unitchecker"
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

// vetDiag is the part of a unitchecker JSON diagnostic a finding uses.
type vetDiag struct {
	Posn    string `json:"posn"`
	Message string `json:"message"`
}

// Main runs as go vet's per-package tool when the go command calls it, else drives go vet and prints JSON lines.
func Main(args []string, stdout, stderr io.Writer) int {
	if vetToolCall(args) {
		return vetTool(stderr)
	}
	fix, patterns := splitFix(args)
	if len(patterns) == 0 || slices.ContainsFunc(patterns, func(a string) bool { return strings.HasPrefix(a, "-") }) {
		fmt.Fprintln(stderr, "usage: goanalyze [-fix] <package pattern>... | <file.go>... (files: formatting only)")
		return ExitError
	}
	_ = proc.Setenv("GOPROXY", "off") // goimports resolves imports offline, like go vet below
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(stderr, "goanalyze:", err)
		return ExitError
	}
	var found []Finding
	if fix {
		err = fixAll(patterns, cwd, stderr)
	} else {
		found, err = run(patterns, cwd, stderr)
	}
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

// splitFix separates a leading -fix from the package patterns.
func splitFix(args []string) (bool, []string) {
	if len(args) > 0 && args[0] == "-fix" {
		return true, args[1:]
	}
	return false, args
}

// vetToolCall is the go command's vet tool protocol: -V=full, -flags, or flags then one unit .cfg file.
func vetToolCall(args []string) bool {
	return len(args) > 0 && (args[0] == "-V=full" || args[0] == "-flags" || strings.HasSuffix(args[len(args)-1], ".cfg"))
}

// vetTool analyses one package from export data; unitchecker.Main exits the process itself.
func vetTool(stderr io.Writer) int {
	table, err := suites()
	if err != nil {
		fmt.Fprintln(stderr, "goanalyze:", err)
		return ExitError
	}
	var all []*analysis.Analyzer
	for _, s := range table {
		all = append(all, s.analyzers...)
	}
	unitchecker.Main(all...)
	return 0
}

func run(patterns []string, cwd string, stderr io.Writer) ([]Finding, error) {
	if named, err := fileArgs(patterns); err != nil || named {
		if err != nil {
			return nil, err
		}
		return importFindings(patterns, cwd, stderr) // go vet needs one package per run; named files get the format check
	}
	table, err := suites()
	if err != nil {
		return nil, err
	}
	out, err := goVet(patterns, "-json")
	if err != nil {
		return nil, err
	}
	tools := map[string]suite{}
	for _, s := range table {
		for _, a := range s.analyzers {
			tools[a.Name] = s
		}
	}
	found, err := filter(out, tools, cwd)
	if err != nil {
		return nil, err
	}
	fmts, err := importFindings(patterns, cwd, stderr)
	if err != nil {
		return nil, err
	}
	return append(found, fmts...), nil
}

// goVet runs this binary as the vet tool, so the go command schedules one process per package and caches results.
func goVet(patterns []string, flags ...string) ([]byte, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	args := append([]string{"vet"}, flags...)
	cmd := exec.CommandContext(context.Background(), "go", append(args, append([]string{"-vettool=" + self}, patterns...)...)...)
	cmd.Env = append(os.Environ(), "GOPROXY=off")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, errors.New(msg)
		}
		return nil, fmt.Errorf("go vet: %w", err)
	}
	return out, nil
}

// filter skips generated files, applies the exclusions and directives, and merges duplicates.
func filter(out []byte, tools map[string]suite, cwd string) ([]Finding, error) {
	src, gen, seen := sources{}, generated{}, map[Finding]bool{}
	var kept []Finding
	err := eachDiag(out, func(name string, d vetDiag) {
		f := finding(name, d, tools[name], cwd)
		if f.file == "" || gen.is(f.file) || seen[f] || !src.keep(f) {
			return
		}
		seen[f] = true
		kept = append(kept, f)
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(kept, func(a, b Finding) int {
		return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Line, b.Line), cmp.Compare(a.Tool, b.Tool),
			cmp.Compare(a.col, b.col), cmp.Compare(a.Rule, b.Rule), cmp.Compare(a.Message, b.Message))
	})
	// golangci's issues.uniq-by-line (default true) keeps one finding per line; assumed first by linter name.
	return slices.CompactFunc(kept, func(a, b Finding) bool { return a.Path == b.Path && a.Line == b.Line }), nil
}

// eachDiag walks go vet's JSON stream: one object per package, mapping analyzer name to diagnostics or an error.
func eachDiag(out []byte, fn func(name string, d vetDiag)) error {
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var tree map[string]map[string]json.RawMessage
		if err := dec.Decode(&tree); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return fmt.Errorf("go vet output: %w", err)
		}
		for pkg, byName := range tree {
			for name, raw := range byName {
				if err := analyzerDiags(pkg, name, raw, fn); err != nil {
					return err
				}
			}
		}
	}
}

// analyzerDiags passes one analyzer's diagnostics to fn; an analyzer that failed on the package is an error.
func analyzerDiags(pkg, name string, raw json.RawMessage, fn func(name string, d vetDiag)) error {
	var failed struct {
		Err string `json:"error"`
	}
	if json.Unmarshal(raw, &failed) == nil && failed.Err != "" {
		return fmt.Errorf("%s on %s: %s", name, pkg, failed.Err)
	}
	var list []vetDiag
	if err := json.Unmarshal(raw, &list); err != nil {
		return fmt.Errorf("go vet output for %s on %s: %w", name, pkg, err)
	}
	for _, d := range list {
		fn(name, d)
	}
	return nil
}

// rePosn splits token.Position.String(): file:line, then :column when known.
var rePosn = regexp.MustCompile(`^(.+?):(\d+)(?::(\d+))?$`)

func finding(name string, d vetDiag, s suite, cwd string) Finding {
	m := rePosn.FindStringSubmatch(d.Posn)
	if m == nil {
		return Finding{}
	}
	line, _ := strconv.Atoi(m[2])
	col, _ := strconv.Atoi(m[3])
	file, ok := inCheckout(m[1], cwd)
	if !ok {
		return Finding{}
	}
	f := Finding{Line: line, Tool: cmp.Or(s.tool, name), Message: d.Message, col: col, file: file}
	if s.ruleIsID {
		f.Rule = name
	}
	f.Path = filepath.ToSlash(file)
	if within(cwd, file) {
		rel, _ := filepath.Rel(cwd, file)
		f.Path = filepath.ToSlash(rel)
	}
	return f
}

// within reports whether file lies inside cwd (relative names are taken against cwd).
func within(cwd, file string) bool {
	rel, err := filepath.Rel(cwd, file)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// inCheckout rebases a cached diagnostic's foreign path onto cwd by its longest existing suffix; false if none exists.
func inCheckout(file, cwd string) (string, bool) {
	if within(cwd, file) || !filepath.IsAbs(file) {
		return file, true
	}
	parts := strings.Split(filepath.ToSlash(file), "/")
	for i := 1; i < len(parts); i++ {
		p := filepath.Join(cwd, filepath.FromSlash(strings.Join(parts[i:], "/")))
		if _, err := os.Stat(p); err == nil {
			return p, true
		}
	}
	return "", false
}

// fixTools are the suites whose suggested fixes -fix applies.
var fixTools = []string{"modernize", "perfsprint"}

// edit is one byte-range replacement in a file.
type edit struct {
	start, end int
	text       string
}

// overlaps reports edits that cannot both apply: crossing ranges, inserts at one offset, or an insert inside a range.
func (e edit) overlaps(o edit) bool {
	inside := func(ins, r edit) bool { return ins.start == ins.end && ins.start > r.start && ins.start < r.end }
	return e.start == o.start || (e.start < o.end && o.start < e.end) || inside(e, o) || inside(o, e)
}

// fixAll applies analyzer fixes to package patterns (named files get none), then formats.
func fixAll(patterns []string, cwd string, stderr io.Writer) error {
	var fixErr error
	if named, _ := fileArgs(patterns); !named {
		fixErr = applyFixes(patterns, cwd, stderr)
	}
	return errors.Join(fixErr, fixFiles(patterns, cwd, stderr))
}

// fixAnalyzers selects the fixTools analyzers and maps each name to its suite.
func fixAnalyzers(table []suite) ([]*analysis.Analyzer, map[string]suite) {
	tools := map[string]suite{}
	var as []*analysis.Analyzer
	for _, s := range table {
		if slices.Contains(fixTools, s.tool) {
			as = append(as, s.analyzers...)
			for _, a := range s.analyzers {
				tools[a.Name] = s
			}
		}
	}
	return as, tools
}

// recordingParse is a packages ParseFile hook that keeps the bytes of each in-checkout file in loaded.
func recordingParse(cwd string, loaded map[string][]byte) func(*token.FileSet, string, []byte) (*ast.File, error) {
	var mu sync.Mutex
	return func(fset *token.FileSet, name string, src []byte) (*ast.File, error) {
		if src == nil {
			data, err := os.ReadFile(name)
			if err != nil {
				return nil, err
			}
			src = data
		}
		key := name
		if !filepath.IsAbs(key) {
			key = filepath.Join(cwd, key)
		}
		if within(cwd, key) {
			mu.Lock()
			loaded[filepath.Clean(key)] = src
			mu.Unlock()
		}
		return parser.ParseFile(fset, name, src, parser.AllErrors|parser.ParseComments)
	}
}

// applyFixes applies each modernize and perfsprint diagnostic's first fix; an overlapping fix is skipped whole.
func applyFixes(patterns []string, cwd string, stderr io.Writer) error {
	table, err := suites()
	if err != nil {
		return err
	}
	as, tools := fixAnalyzers(table)
	loaded := map[string][]byte{}
	cfg := &packages.Config{Mode: packages.LoadAllSyntax, Dir: cwd, Tests: true, ParseFile: recordingParse(cwd, loaded)}
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		return err
	}
	var failed []error // best effort on the rest, but the run reports what could not be analysed
	pkgs = slices.DeleteFunc(pkgs, func(p *packages.Package) bool {
		if len(p.Errors) > 0 {
			failed = append(failed, fmt.Errorf("no analyzer fixes for %s: %v", p.ID, p.Errors[0]))
		}
		return len(p.Errors) > 0
	})
	if len(pkgs) == 0 {
		return errors.Join(failed...)
	}
	graph, err := checker.Analyze(as, pkgs, nil)
	if err != nil {
		return err
	}
	for _, act := range graph.Roots {
		if act.Err != nil {
			failed = append(failed, fmt.Errorf("no fixes from %s: %w", act, act.Err))
		}
	}
	groups, snaps := collectEdits(graph, tools, loaded, cwd, stderr)
	return errors.Join(append(failed, writeGroups(groups, snaps, cwd, stderr))...)
}

// mergeGroups is the union of the groups' edits per file, each edit once.
func mergeGroups(groups []map[string][]edit) map[string][]edit {
	byFile := map[string][]edit{}
	for _, g := range groups {
		for p, es := range g {
			for _, e := range es {
				if !slices.Contains(byFile[p], e) {
					byFile[p] = append(byFile[p], e)
				}
			}
		}
	}
	return byFile
}

// renderAll renders every file; the second result names files that failed validation, after reporting each.
func renderAll(byFile map[string][]edit, snaps map[string][]byte, cwd string, stderr io.Writer) (map[string][]byte, map[string]bool) {
	results, bad := map[string][]byte{}, map[string]bool{}
	for _, p := range slices.Sorted(maps.Keys(byFile)) {
		res, reason, err := renderEdited(p, byFile[p], snaps[p])
		if err != nil {
			reason = err.Error() // one unreadable file skips only its own fixes
		}
		if reason != "" {
			fmt.Fprintf(stderr, "goanalyze: skipped fixes touching %s: %s\n", relPath(p, cwd), reason)
			bad[p] = true
			continue
		}
		results[p] = res
	}
	return results, bad
}

// commitAll writes every result; if one write fails, the files already written go back to their loaded bytes.
func commitAll(results, snaps map[string][]byte) error {
	var done []string
	for _, p := range slices.Sorted(maps.Keys(results)) {
		err := writeIfUnchanged(p, snaps[p], results[p])
		if err != nil {
			err = fmt.Errorf("%s: %w", p, err)
			for _, d := range done {
				if cur, rd := os.ReadFile(d); rd != nil || !bytes.Equal(cur, results[d]) {
					err = errors.Join(err, fmt.Errorf("not restoring %s: changed since written", d))
				} else if rerr := writeAtomic(d, snaps[d]); rerr != nil {
					err = errors.Join(err, fmt.Errorf("rollback %s: %w", d, rerr))
				} else {
					err = errors.Join(err, fmt.Errorf("restored %s", d))
				}
			}
			return err
		}
		done = append(done, p)
	}
	return nil
}

// writeIfUnchanged replaces p with data only while p still holds the bytes the fix was rendered from.
func writeIfUnchanged(p string, want, data []byte) error {
	cur, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	if !bytes.Equal(cur, want) {
		return errors.New("changed since it was loaded; not overwriting")
	}
	return writeAtomic(p, data)
}

// writeGroups writes the fixes; a group touching a failing file is dropped whole and the rest re-rendered.
func writeGroups(groups []map[string][]edit, snaps map[string][]byte, cwd string, stderr io.Writer) error {
	for {
		results, bad := renderAll(mergeGroups(groups), snaps, cwd, stderr)
		if len(bad) == 0 {
			return commitAll(results, snaps)
		}
		groups = slices.DeleteFunc(groups, func(g map[string][]edit) bool {
			return slices.ContainsFunc(slices.Collect(maps.Keys(g)), func(p string) bool { return bad[p] })
		})
	}
}

// collectEdits gathers non-conflicting fix edits per file, skipping generated, excluded and nolint-covered findings.
func collectEdits(graph *checker.Graph, tools map[string]suite, loaded map[string][]byte, cwd string, stderr io.Writer) ([]map[string][]edit, map[string][]byte) {
	var groups []map[string][]edit
	byFile, snaps, src, gen := map[string][]edit{}, map[string][]byte{}, sources{}, generated{}
	for _, act := range graph.Roots {
		if act.Err != nil {
			continue
		}
		for _, d := range act.Diagnostics {
			if len(d.SuggestedFixes) == 0 {
				continue
			}
			pos := act.Package.Fset.PositionFor(d.Pos, false)
			f := finding(act.Analyzer.Name, vetDiag{Posn: pos.String(), Message: d.Message}, tools[act.Analyzer.Name], cwd)
			if f.file == "" || gen.is(f.file) || !src.keep(f) {
				continue
			}
			planned, full, reason := planGroup(act.Package.Fset, d.SuggestedFixes[0], byFile, fixEnv{tool: tools[act.Analyzer.Name], cwd: cwd, src: src, gen: gen, snaps: snaps, loaded: loaded})
			if reason != "" {
				fmt.Fprintf(stderr, "goanalyze: skipped fix at %s: %s\n", pos, reason)
				continue
			}
			for p, es := range planned {
				byFile[p] = append(byFile[p], es...)
			}
			groups = append(groups, full)
		}
	}
	return groups, snaps
}

// fixEnv is what planFix needs to judge each edit target: eligibility filters and the source snapshots it fills.
type fixEnv struct {
	tool  suite
	cwd   string
	src   sources
	gen   generated
	snaps map[string][]byte
	// loaded holds the bytes each file was parsed from at load time.
	loaded map[string][]byte
}

// target keeps an edit's exact file; false when generated, excluded or outside the checkout (never rebased).
func (v fixEnv) target(file string, line int) (string, bool) {
	p := file
	if !filepath.IsAbs(p) || !within(v.cwd, p) || v.gen.is(p) {
		return "", false
	}
	return p, v.src.keep(Finding{Line: line, Tool: v.tool.tool, file: p, Path: relPath(p, v.cwd)})
}

// snapshot records p's load-time bytes in snaps unless known or snaps already hold it; false when p was not loaded.
func snapshot(p string, known, snaps, loaded map[string][]byte) bool {
	if _, ok := known[p]; ok {
		return true
	}
	if _, ok := snaps[p]; ok {
		return true
	}
	data, ok := loaded[p]
	if !ok {
		return false
	}
	snaps[p] = data
	return true
}

// classify reports whether e duplicates one of existing, or else whether it overlaps one.
func classify(existing []edit, e edit) (dup, overlap bool) {
	for _, o := range existing {
		if o == e {
			dup = true
		} else if o.overlaps(e) {
			return false, true
		}
	}
	return dup, false
}

// planGroup returns a fix's new and all edits per file; a non-empty reason skips the fix.
func planGroup(fset *token.FileSet, fix analysis.SuggestedFix, have map[string][]edit, env fixEnv) (map[string][]edit, map[string][]edit, string) {
	planned, full := map[string][]edit{}, map[string][]edit{}
	snaps := map[string][]byte{}
	for _, te := range fix.TextEdits {
		end := cmp.Or(te.End, te.Pos)
		start, stop := fset.PositionFor(te.Pos, false), fset.PositionFor(end, false)
		if start.Filename != stop.Filename {
			return nil, nil, "edit spans files"
		}
		p, ok := env.target(start.Filename, start.Line)
		if !ok {
			return nil, nil, "ineligible target (generated, excluded or outside the checkout)"
		}
		if !snapshot(p, env.snaps, snaps, env.loaded) {
			return nil, nil, "target file not loaded"
		}
		start.Filename = p
		e := edit{start: start.Offset, end: stop.Offset, text: string(te.NewText)}
		dup, overlap := classify(append(slices.Clone(have[start.Filename]), planned[start.Filename]...), e)
		if overlap {
			return nil, nil, "overlaps another fix"
		}
		full[start.Filename] = append(full[start.Filename], e)
		if !dup {
			planned[start.Filename] = append(planned[start.Filename], e)
		}
	}
	maps.Copy(env.snaps, snaps)
	return planned, full, ""
}

// renderEdited applies a file's edits back to front and formats it; a non-empty reason means do not write.
func renderEdited(p string, es []edit, snap []byte) (res []byte, reason string, err error) {
	src, err := os.ReadFile(p)
	if err != nil {
		return nil, "", err
	}
	if !bytes.Equal(src, snap) {
		return nil, "file changed since load", nil
	}
	es = slices.Clone(es)
	slices.SortFunc(es, func(a, b edit) int { return cmp.Compare(b.start, a.start) })
	out := string(src)
	for _, e := range es {
		if e.start < 0 || e.end < e.start || e.end > len(out) {
			return nil, "edit out of range", nil
		}
		out = out[:e.start] + e.text + out[e.end:]
	}
	res, err = formatted(p, []byte(out))
	if err != nil {
		return nil, "result does not parse: " + err.Error(), nil
	}
	return res, "", nil
}
