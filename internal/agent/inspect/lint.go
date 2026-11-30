// `agents lint`: the static checks a leaf runs on files in any language, from the steps table; never a test runner.

package inspect

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/review/source"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// Exit codes of Check; 1 is a finding.
const (
	CheckExitFindings = 1
	CheckExitUsage    = 2
)

// checkStepTimeout bounds one check; a check past it is reported skipped (timed out) rather than hanging.
const checkStepTimeout = 5 * time.Minute

// CheckStatus is one check row's outcome.
type CheckStatus string

const (
	CheckOK       CheckStatus = "ok"
	CheckFindings CheckStatus = "findings"
	CheckSkipped  CheckStatus = "skipped"
)

// The row for a file no toolchain covers.
const (
	toolchainNone = "none"
	checkStatic   = "static"
	kindSource    = "source" // the size and complexity caps, run over every file a detector reads
)

type LintOptions struct {
	Dir   string   // relative paths and printed paths are read against it
	Paths []string // files or directories; none: the files changed against HEAD plus untracked ones
	// Recursive expands a directory to its whole subtree; default is the directory's own files, i.e. one package.
	Recursive bool
	JSON      bool
	Out, Err  io.Writer
}

// PackageLintOptions is one `review lint` run: Go package patterns under Dir, issues new since Base only.
type PackageLintOptions struct {
	Dir, Base, Format string
	Pkgs              []string
	Out, Err          io.Writer
}

// pkgPattern is `.`, `./...` or ./path[/...]; anything else is refused before the lint runs.
var pkgPattern = regexp.MustCompile(`^\.(?:/\.\.\.|/[A-Za-z0-9_][A-Za-z0-9_./-]*)?$`)

// LintPackages runs golangci-lint (own config) or goanalyze (harness repo) on o.Pkgs, new since Base; exit 0, 1, 2.
func LintPackages(o PackageLintOptions) int {
	if err := helptext.CheckFormat(cmp.Or(o.Format, helptext.Text)); err != nil {
		fmt.Fprintf(o.Err, "review lint: %v\n", err)
		return CheckExitUsage
	}
	if len(o.Pkgs) == 0 {
		fmt.Fprintln(o.Err, "review lint: want at least one Go package pattern (./path or ./path/...)")
		return CheckExitUsage
	}
	for _, pkg := range o.Pkgs {
		if !pkgPattern.MatchString(pkg) || strings.Contains(strings.TrimSuffix(strings.TrimSuffix(pkg, "..."), "/"), "..") {
			fmt.Fprintf(o.Err, "review lint: invalid Go package pattern %q: want ./path or ./path/..., no parent traversal\n", pkg)
			return CheckExitUsage
		}
	}
	ctx, cancel := context.WithTimeout(withStepEnv(context.Background(), checkEnv()), checkStepTimeout)
	defer cancel()
	if out, err := gateRun(ctx, o.Dir, "go", append([]string{"list"}, o.Pkgs...)...); err != nil {
		fmt.Fprintf(o.Err, "review lint: go list: %s\n", strings.TrimSpace(out+errText(out, err)))
		return CheckExitUsage
	}
	st, in, changed, err := lintStep(ctx, o)
	if err != nil {
		fmt.Fprintf(o.Err, "review lint: %v\n", err)
		return CheckExitUsage
	}
	res, took := runDef(ctx, gateDef{st.gate, false, stepGate(st), st.parse}, in)
	if changed != nil {
		res.Findings = slices.DeleteFunc(res.Findings, func(f Finding) bool { return !onChangedLine(changed, f) })
	}
	g := checkGroup{tc: toolchain{kind: kindGo}, root: o.Dir}
	found := g.findings(res.Findings, o.Dir)
	return printCheck(LintOptions{Out: o.Out, Err: o.Err, JSON: o.Format == helptext.JSON}, CheckReport{
		Checks: g.rows(st.gate, g.units(st, in, o.Dir), res, found, took), Findings: found,
	})
}

// lintStep picks the tool: the repo's own golangci config, else goanalyze in the harness repo (new lines only).
func lintStep(ctx context.Context, o PackageLintOptions) (st step, in gateInput, changed map[string][][2]int, err error) {
	base := cmp.Or(o.Base, "main")
	st, in = stepFor(gateGoanalyze), gateInput{root: o.Dir, pkgs: o.Pkgs, strict: true}
	switch {
	case isHarnessRepo(o.Dir): // goanalyze covers the harness module; golangci is skipped there
		if changed, err = changedLines(ctx, o.Dir, base); err != nil {
			err = fmt.Errorf("new issues since %s: %w", base, err)
		}
	case hasGolangciConfig(o.Dir): // strict: a missing golangci-lint fails, never a fall back to goanalyze
		st = stepFor(gateGolangci)
		st.cmd = slices.Insert(slices.Clone(st.cmd), 2, "--new-from-rev="+base)
	default:
		st.ready = func(string) string { return "no Go linter configured" }
	}
	return st, in, changed, err
}

// changedLines maps each Go file changed since base to its added line ranges; untracked files count whole.
func changedLines(ctx context.Context, dir, base string) (map[string][][2]int, error) {
	out, err := proc.RunGitRaw(ctx, dir, "-c", "core.quotepath=off", "diff", "--src-prefix=a/", "--dst-prefix=b/", "--relative", "-U0", "--no-color", base, "--", "*.go")
	if err != nil {
		return nil, err
	}
	changed := map[string][][2]int{}
	file := ""
	for line := range strings.Lines(out) {
		line = strings.TrimRight(line, "\r\n")
		if rest, ok := strings.CutPrefix(line, "+++ "); ok {
			file = ""
			if strings.HasPrefix(rest, `"`) {
				if u, err := strconv.Unquote(rest); err == nil {
					rest = u
				}
			}
			if name, ok := strings.CutPrefix(rest, "b/"); ok {
				file = name
				changed[file] = nil
			}
		} else if m := hunkHeader.FindStringSubmatch(line); m != nil && file != "" {
			start, _ := strconv.Atoi(m[1])
			n := 1
			if m[2] != "" {
				n, _ = strconv.Atoi(m[2])
			}
			if n > 0 {
				changed[file] = append(changed[file], [2]int{start, start + n - 1})
			}
		}
	}
	untracked, err := proc.GitNUL(ctx, dir, "ls-files", "-z", "--others", "--exclude-standard", "--", "*.go")
	for _, f := range untracked {
		changed[f] = [][2]int{{1, math.MaxInt}}
	}
	return changed, err
}

// hunkHeader reads the new-file side of a unified diff hunk header: start and optional count.
var hunkHeader = regexp.MustCompile(`^@@ -\S+ \+(\d+)(?:,(\d+))? @@`)

// onChangedLine keeps a finding on an added line; a goimports row names the file, so any change to it counts.
func onChangedLine(changed map[string][][2]int, f Finding) bool {
	if f.Path == "" { // a tool error names no file; changed lines cannot judge it
		return true
	}
	ranges, ok := changed[f.Path]
	if !ok {
		return false
	}
	return f.Tool == "goimports" || slices.ContainsFunc(ranges, func(r [2]int) bool { return f.Line >= r[0] && f.Line <= r[1] })
}

// CheckRow is one (file, package or project; check) result.
type CheckRow struct {
	Path       string      `json:"path"`
	Toolchain  string      `json:"toolchain"`
	Check      string      `json:"check"`
	Status     CheckStatus `json:"status"`
	Count      int         `json:"count,omitempty"`
	Reason     string      `json:"reason,omitempty"`
	DurationMS int64       `json:"duration_ms"`
}

// CheckReport is the whole answer, also the --format json document.
type CheckReport struct {
	Checks   []CheckRow `json:"checks"`
	Findings []Finding  `json:"findings"`
}

// toolchain is a step kind's file extensions and the files that mark its project root.
type toolchain struct {
	kind    string
	exts    []string
	markers []string
}

var toolchains = []toolchain{
	{kindGo, []string{".go"}, []string{"go.mod"}},
	{kindPython, []string{".py", ".pyi"}, []string{"pyproject.toml", "setup.cfg", "ruff.toml", ".ruff.toml"}},
	{kindTypeScript, []string{".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs"}, []string{"tsconfig.json", "package.json"}},
	{kindRust, []string{".rs"}, []string{"Cargo.toml"}},
	{kindShell, []string{".sh", ".bash"}, nil},
	{kindMarkdown, []string{".md"}, nil},
	{kindYAML, []string{".yml", ".yaml"}, nil},
}

// globs covers every file of the toolchain's extensions, wherever it sits in the project.
func (tc toolchain) globs() []string {
	out := make([]string, len(tc.exts))
	for i, e := range tc.exts {
		out[i] = "**/*" + e
	}
	return out
}

// checkGroup is one toolchain's files in one project; every step runs in root.
type checkGroup struct {
	tc    toolchain
	root  string
	files []string // slash paths relative to root
}

// Check runs each file's toolchain steps in its project; exit 0 all ok or skipped, 1 a finding, 2 usage.
func Lint(o LintOptions) int {
	ctx := context.Background()
	files, err := checkFiles(ctx, o)
	if err != nil {
		fmt.Fprintf(o.Err, "agents lint: %v\n", err)
		return CheckExitUsage
	}
	groups, skipped := groupFiles(files, o.Dir)
	parts := make([]CheckReport, len(groups))
	parallel.Rethrow(parallel.All(len(groups), func(i int) error {
		parts[i] = groups[i].run(ctx, o.Dir)
		tree := groups[i].treeReport(ctx, o.Dir)
		parts[i].Checks = append(parts[i].Checks, tree.Checks...)
		parts[i].Findings = append(parts[i].Findings, tree.Findings...)
		return nil
	})...)
	rep := CheckReport{Checks: []CheckRow{}, Findings: []Finding{}}
	for _, p := range parts {
		rep.Checks = append(rep.Checks, p.Checks...)
		rep.Findings = append(rep.Findings, p.Findings...)
	}
	caps := capsReport(ctx, files, o.Dir)
	rep.Checks = append(append(rep.Checks, caps.Checks...), skipped...)
	rep.Findings = append(rep.Findings, caps.Findings...)
	return printCheck(o, rep)
}

// checkFiles resolves the named paths to absolute files; a path that does not exist is a usage error.
func checkFiles(ctx context.Context, o LintOptions) ([]string, error) {
	if len(o.Paths) == 0 {
		return changedFiles(ctx, o.Dir)
	}
	var out, missing []string
	for _, p := range o.Paths {
		abs := p
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(o.Dir, p)
		}
		st, err := os.Stat(abs)
		switch {
		case err != nil:
			missing = append(missing, p)
		case st.IsDir():
			fs, err := ownFiles(abs) // one directory is one package: a tree is asked for by name, never by default
			if o.Recursive {
				fs, err = dirFiles(ctx, abs)
			}
			if err != nil {
				return nil, err
			}
			out = append(out, fs...)
		default:
			out = append(out, filepath.Clean(abs))
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("no such file or directory: %s", strings.Join(missing, ", "))
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// changedFiles is the `agents diff` change set against HEAD, untracked files included, without deletions.
func changedFiles(ctx context.Context, dir string) ([]string, error) {
	root, err := repoRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("no paths given and %w", err)
	}
	changed, err := collectChanges(ctx, root, "HEAD")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, f := range changed {
		if f.Status != "D" {
			out = append(out, filepath.Join(root, filepath.FromSlash(f.Path)))
		}
	}
	return out, nil
}

// dirFiles lists a dir's tracked and unignored tree in a repo, else every file outside dot dirs and node_modules.
func dirFiles(ctx context.Context, dir string) ([]string, error) {
	var out []string
	if top, _ := paths.CheckoutOf(dir); top != "" {
		rels, err := proc.GitNUL(ctx, dir, "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", ".")
		for _, r := range rels {
			if p := filepath.Join(dir, filepath.FromSlash(r)); regularFile(p) {
				out = append(out, p)
			}
		}
		return out, err
	}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && p != dir && (strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules"):
			return filepath.SkipDir
		case d.Type().IsRegular():
			out = append(out, p)
		}
		return nil
	})
	return out, err
}

// ownFiles are the regular, non-dot files directly in dir.
func ownFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		if e.Type().IsRegular() && !strings.HasPrefix(e.Name(), ".") {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out, err
}

func regularFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

// groupFiles groups files by toolchain and project root; a file no toolchain covers becomes a skipped row.
func groupFiles(files []string, cwd string) ([]*checkGroup, []CheckRow) {
	var groups []*checkGroup
	var skipped []CheckRow
	byKey := map[[2]string]*checkGroup{}
	for _, f := range files {
		i := slices.IndexFunc(toolchains, func(tc toolchain) bool { return slices.Contains(tc.exts, filepath.Ext(f)) })
		if i < 0 {
			skipped = append(skipped, CheckRow{Path: displayPath(cwd, f), Toolchain: toolchainNone, Check: checkStatic,
				Status: CheckSkipped, Reason: "no static check for " + cmp.Or(filepath.Ext(f), filepath.Base(f))})
			continue
		}
		tc := toolchains[i]
		root := projectRoot(f, tc.markers)
		g := byKey[[2]string{tc.kind, root}]
		if g == nil {
			g = &checkGroup{tc: tc, root: root}
			byKey[[2]string{tc.kind, root}] = g
			groups = append(groups, g)
		}
		rel, _ := filepath.Rel(root, f)
		g.files = append(g.files, filepath.ToSlash(rel))
	}
	return groups, skipped
}

// projectRoot is the nearest dir above file holding a marker, searched up to the checkout top; else top or file's dir.
func projectRoot(file string, markers []string) string {
	top, _ := paths.CheckoutOf(filepath.Dir(file))
	for d := filepath.Dir(file); len(markers) > 0; d = filepath.Dir(d) {
		if slices.ContainsFunc(markers, func(m string) bool { return paths.FileExists(filepath.Join(d, m)) }) {
			return d
		}
		if d == top || filepath.Dir(d) == d {
			break
		}
	}
	return cmp.Or(top, filepath.Dir(file))
}

// run runs every step of the group's kind, in table order, and splits the results into rows.
func (g *checkGroup) run(ctx context.Context, cwd string) CheckReport {
	in := gateInput{root: g.root, files: g.files, pkgs: g.packages()}
	var rep CheckReport
	for _, st := range steps {
		if st.kind != g.tc.kind {
			continue
		}
		st.globs = g.tc.globs()
		res, took := runDef(ctx, gateDef{st.gate, false, stepGate(st), st.parse}, in)
		if st.gate == gateVet || st.gate == gateBuild {
			res.Findings = append(res.Findings, g.unvetted(ctx, in.pkgs, res)...)
		}
		found := g.findings(res.Findings, cwd)
		rep.Checks = append(rep.Checks, g.rows(st.gate, g.units(st, in, cwd), res, found, took)...)
		rep.Findings = append(rep.Findings, found...)
	}
	return rep
}

// packages names each Go file's package as a ./dir path under the module root; never ./...
func (g *checkGroup) packages() []string {
	if g.tc.kind != kindGo {
		return nil
	}
	var out []string
	for _, f := range g.files {
		if dir := filepath.ToSlash(filepath.Dir(f)); !slices.Contains(strings.Split(dir, "/"), "testdata") {
			out = append(out, "./"+dir)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// runDef runs one gate under the check deadline; a gate that fails with no output still yields a finding.
func runDef(ctx context.Context, d gateDef, in gateInput) (GateResult, time.Duration) {
	sctx, cancel := context.WithTimeout(withStepEnv(ctx, checkEnv()), checkStepTimeout)
	defer cancel()
	start := time.Now()
	r := runGate(sctx, d, in)
	switch {
	case errors.Is(sctx.Err(), context.DeadlineExceeded):
		r.Status, r.Reason, r.Findings = "skip", "timed out", nil
	case r.Status == "FAIL" && len(r.Findings) == 0:
		r.Findings = []Finding{{Tool: d.name, Message: "failed with no output"}}
	}
	return r, time.Since(start)
}

// capsGates are the `agents diff --check` gates behind the size and complexity caps, run with the same thresholds.
var capsGates = []gateDef{{"complexity", false, complexityGate, parseComplexity}, {"quality", false, qualityGate, parseQuality}}

// capsReport runs the caps over the source files, per checkout; only what differs from HEAD counts, so old debt passes.
func capsReport(ctx context.Context, files []string, cwd string) CheckReport {
	byRoot := map[string][]string{}
	for _, f := range files {
		if source.DetectLanguage(f) == "" || slices.Contains(strings.Split(filepath.ToSlash(f), "/"), "testdata") {
			continue
		}
		top, _ := paths.CheckoutOf(filepath.Dir(f))
		root := cmp.Or(top, filepath.Dir(f))
		rel, _ := filepath.Rel(root, f)
		byRoot[root] = append(byRoot[root], filepath.ToSlash(rel))
	}
	rep := CheckReport{Checks: []CheckRow{}, Findings: []Finding{}}
	for _, root := range slices.Sorted(maps.Keys(byRoot)) {
		g := &checkGroup{tc: toolchain{kind: kindSource}, root: root, files: byRoot[root]}
		in := capsInput(ctx, root, g.files)
		units := make([]string, len(g.files))
		for i, r := range g.files {
			units[i] = displayPath(cwd, filepath.Join(root, filepath.FromSlash(r)))
		}
		top, _ := paths.CheckoutOf(root)
		for _, d := range capsGates {
			res, took := GateResult{Name: d.name, Status: "skip", Reason: "not in a git checkout"}, time.Duration(0)
			if top != "" || d.name != "quality" { // the quality caps read git diffs; the detectors need no repo
				res, took = runDef(ctx, d, in)
			}
			if res.Reason == "advisory" { // COMPLEXITY_GATE=recommended: shown by `agents diff`, never a failure
				res.Findings = nil
			}
			found := g.findings(res.Findings, cwd)
			rep.Checks = append(rep.Checks, g.rows(d.name, units, res, found, took)...)
			rep.Findings = append(rep.Findings, found...)
		}
	}
	return rep
}

// capsInput is the gate input for files in root: the base is HEAD, and a file's old path comes from the change set.
func capsInput(ctx context.Context, root string, rels []string) gateInput {
	top, _ := paths.CheckoutOf(root)
	var changed []DiffFile
	if top != "" {
		changed, _ = collectChanges(ctx, root, "HEAD") // no change set: every file is read against its own HEAD blob
	}
	in := newGateInput(root, "HEAD", changed)
	in.files, in.srcs, in.pkgs = rels, rels, nil
	for _, r := range rels {
		if in.old[r] == "" && top != "" { // outside a repo there is no base: every finding counts
			in.old[r] = r
		}
	}
	return in
}

// checkEnv keeps every check offline (a cached Go toolchain still runs); bytecode goes to harness state.
func checkEnv() []string {
	return []string{"GOPROXY=off", "CARGO_NET_OFFLINE=true",
		"PYTHONPYCACHEPREFIX=" + filepath.Join(paths.StateDir(), "inspect", "pycache")}
}

type stepEnvKey struct{}

// withStepEnv adds env entries runGateCmd appends after the process environment.
func withStepEnv(ctx context.Context, env []string) context.Context {
	return context.WithValue(ctx, stepEnvKey{}, env)
}

func stepEnv(ctx context.Context) []string {
	env, _ := ctx.Value(stepEnvKey{}).([]string)
	return env
}

// findings re-roots tool paths, relative to the project, onto the working directory.
func (g *checkGroup) findings(rows []Finding, cwd string) []Finding {
	out := make([]Finding, 0, len(rows))
	for _, f := range rows {
		if f.Path != "" && !filepath.IsAbs(f.Path) && !strings.HasPrefix(f.Path, "~/") && !strings.HasPrefix(f.Path, "<tmp>/") {
			f.Path = displayPath(cwd, filepath.Join(g.root, filepath.FromSlash(f.Path)))
		}
		out = append(out, f)
	}
	return out
}

// units are the row paths of a step: its files, its packages, or the project.
func (g *checkGroup) units(st step, in gateInput, cwd string) []string {
	var rels []string
	switch {
	case slices.Contains(st.cmd, "{files}"):
		rels = match(in.files, st.globs)
	case slices.Contains(st.cmd, "{pkgs}"):
		rels = in.pkgs
	}
	if len(rels) == 0 {
		rels = []string{"."}
	}
	out := make([]string, len(rels))
	for i, r := range rels {
		out[i] = displayPath(cwd, filepath.Join(g.root, filepath.FromSlash(r)))
	}
	return out
}

// rows gives each unit its status; a finding outside every unit counts against the first, so none is hidden.
func (g *checkGroup) rows(check string, units []string, res GateResult, found []Finding, took time.Duration) []CheckRow {
	counts := make([]int, len(units))
	for _, f := range found {
		i := slices.Index(units, f.Path) // a package-level finding names the package dir, which is also a parent unit's dir
		if i < 0 {
			i = slices.IndexFunc(units, func(u string) bool { return filepath.Dir(f.Path) == u })
		}
		counts[max(i, 0)]++
	}
	out := make([]CheckRow, len(units))
	for i, u := range units {
		r := CheckRow{Path: u, Toolchain: g.tc.kind, Check: check, Status: CheckOK, DurationMS: took.Milliseconds()}
		switch {
		case res.Status == "skip":
			r.Status, r.Reason = CheckSkipped, res.Reason
		case counts[i] > 0:
			r.Status, r.Count = CheckFindings, counts[i]
		}
		out[i] = r
	}
	return out
}

func displayPath(cwd, abs string) string {
	if rel, err := filepath.Rel(cwd, abs); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
		return filepath.ToSlash(rel)
	}
	return abs
}

// printCheck prints the rows, the findings and one summary line (or the JSON report) and returns the exit code.
func printCheck(o LintOptions, rep CheckReport) int {
	code := 0
	if len(rep.Findings) > 0 {
		code = CheckExitFindings
	}
	if o.JSON {
		if err := helptext.WriteJSON(o.Out, rep); err != nil {
			fmt.Fprintf(o.Err, "agents lint: %v\n", err)
			return 1
		}
		return code
	}
	for _, r := range rep.Checks {
		status := string(r.Status)
		switch r.Status {
		case CheckFindings:
			status = fmt.Sprintf("findings %d", r.Count)
		case CheckSkipped:
			status = "skipped (" + r.Reason + ")"
		}
		fmt.Fprintf(o.Out, "%s  %s  %s\n", r.Path, r.Check, status)
	}
	for _, f := range rep.Findings {
		fmt.Fprintln(o.Out, f)
	}
	fmt.Fprintln(o.Out, checkSummary(rep))
	return code
}

func checkSummary(rep CheckReport) string {
	n := map[CheckStatus]int{}
	for _, r := range rep.Checks {
		n[r.Status]++
	}
	return fmt.Sprintf("%d check(s): %d ok, %d with findings, %d skipped; %d finding(s)",
		len(rep.Checks), n[CheckOK], n[CheckFindings], n[CheckSkipped], len(rep.Findings))
}

// configured skips a step whose tool the project does not configure.
func configured(tool string, has func(dir string) bool) func(string) string {
	return func(dir string) string {
		if has(dir) {
			return ""
		}
		return tool + " not configured for the project"
	}
}

func needsFile(name string) func(string) string {
	return func(dir string) string {
		if paths.FileExists(filepath.Join(dir, name)) {
			return ""
		}
		return "no " + name
	}
}

// onPath skips a step whose helper binary (cargo-clippy behind `cargo clippy`) is not installed.
func onPath(tool string) func(string) string {
	return func(string) string {
		if _, err := gateLookPath(tool); err == nil {
			return ""
		}
		return tool + " not installed"
	}
}

// anyFile reports whether dir holds a file matching one of the globs.
func anyFile(globs ...string) func(string) bool {
	return func(dir string) bool {
		return slices.ContainsFunc(globs, func(g string) bool {
			m, _ := filepath.Glob(filepath.Join(dir, g))
			return len(m) > 0
		})
	}
}

// hasTable reports whether dir's TOML or INI file has a [table] or [table.*] header.
func hasTable(file, table string) func(string) bool {
	return func(dir string) bool {
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			return false
		}
		for line := range strings.Lines(string(data)) {
			h := strings.TrimSpace(line)
			if strings.HasPrefix(h, "["+table+"]") || strings.HasPrefix(h, "["+table+".") {
				return true
			}
		}
		return false
	}
}

func either(checks ...func(string) bool) func(string) bool {
	return func(dir string) bool {
		return slices.ContainsFunc(checks, func(f func(string) bool) bool { return f(dir) })
	}
}

var (
	hasRuffConfig    = either(anyFile("ruff.toml", ".ruff.toml"), hasTable("pyproject.toml", "tool.ruff"))
	hasPyrightConfig = either(anyFile("pyrightconfig.json"), hasTable("pyproject.toml", "tool.pyright"))
	hasMypyConfig    = either(anyFile("mypy.ini", ".mypy.ini"), hasTable("pyproject.toml", "tool.mypy"), hasTable("setup.cfg", "mypy"))
)
