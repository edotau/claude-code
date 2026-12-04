package gate

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/pool"
	"github.com/edotau/claude-code/internal/platform/proc"
)

const maxGateDiagBytes = 64 << 10

// DefaultSlowPackageLimit is the per-package test duration threshold (R21 owner exception).
const DefaultSlowPackageLimit = 5 * time.Second // R21 owner exception

// PackageTiming records the outcome and duration of testing a single Go package.
type PackageTiming struct {
	Package string
	Elapsed time.Duration
	Cached  bool
	Passed  bool
	Failed  bool
}

// Result reports the outcome of a Gate.Run invocation.
type Result struct {
	Passed       bool
	Full         bool
	Packages     []string
	Timings      []PackageTiming
	SlowPackages []PackageTiming
	SlowerTests  []string // packages whose edited tests ran longer than at the lane's base (R41), with both times
	Warnings     []string // checks that could not run and let the lane through, e.g. a skipped R41 time check
	Output       string
	Err          error
	BuildVet     time.Duration // wall time of go build + go vet; zero for custom and non-Go gates
}

// RunOptions configures a single Gate.Run execution.
type RunOptions struct {
	BaseOID, CommitOID string
	Scope              []string
	Changed            []string
	Full               bool
	SlowLimit          time.Duration
	CustomCmd          string
}

type graphEntry struct {
	graph *PkgGraph
	raw   []rawGoPkg
}

// Gate coordinates scoped Go package graph caching, test stamps, and multi-toolchain test execution.
type Gate struct {
	MainDir      string
	CommonGitDir string
	mu           sync.Mutex
	graphs       map[string]*PkgGraph
	rawPkgs      map[string][]rawGoPkg
	sf           singleflight[graphEntry]
}

// New constructs a Gate rooted at mainDir with shared git state under commonGitDir.
func New(mainDir, commonGitDir string) *Gate {
	return &Gate{
		MainDir:      mainDir,
		CommonGitDir: commonGitDir,
		graphs:       make(map[string]*PkgGraph),
		rawPkgs:      make(map[string][]rawGoPkg),
	}
}

// Run executes the verification gate in slot using the configured RunOptions.
func (g *Gate) Run(ctx context.Context, slot *pool.Slot, opt RunOptions) Result {
	dir, budget := g.slotDirAndBudget(slot)
	if strings.TrimSpace(opt.CustomCmd) != "" {
		out, err := runShellCmd(ctx, dir, budget, opt.CustomCmd)
		return Result{Passed: err == nil, Full: opt.Full, Output: out, Err: err}
	}
	if !hasFile(dir, "go.mod") {
		return runNonGoFallback(ctx, dir, budget, opt.Full)
	}
	return g.runGoGate(ctx, dir, budget, opt)
}

func (g *Gate) slotDirAndBudget(slot *pool.Slot) (string, int) {
	dir := g.MainDir
	budget := max(1, runtime.NumCPU())
	if slot != nil {
		if strings.TrimSpace(slot.Dir) != "" {
			dir = slot.Dir
		}
		if slot.Budget > 0 {
			budget = slot.Budget
		}
	}
	return dir, budget
}

type goRunCtx struct {
	dir     string
	budget  int
	opt     RunOptions
	full    bool
	pkgs    []string
	changed map[string]bool
	graph   *PkgGraph
	outBuf  *strings.Builder
}

func (g *Gate) runGoGate(ctx context.Context, dir string, budget int, opt RunOptions) Result {
	pkgs, full, changedDirs, graph, err := g.resolveGoRunScope(ctx, dir, opt)
	if err != nil {
		return Result{Full: opt.Full, Err: err}
	}
	if !full && len(pkgs) == 0 {
		return Result{Passed: true, Packages: []string{}}
	}
	var outBuf strings.Builder
	bvStart := time.Now()
	out, err := runBuildAndVet(ctx, dir, budget, full, pkgs)
	buildVet := time.Since(bvStart)
	if err != nil {
		return Result{Full: full, Packages: pkgs, Output: out, Err: err, BuildVet: buildVet}
	} else if out != "" {
		outBuf.WriteString(out)
	}
	rc := goRunCtx{dir: dir, budget: budget, opt: opt, full: full, pkgs: pkgs, changed: changedDirs, graph: graph, outBuf: &outBuf}
	res := g.executeGoTests(ctx, rc)
	res.BuildVet = buildVet
	return res
}

func (g *Gate) resolveGoRunScope(ctx context.Context, dir string, opt RunOptions) (pkgs []string, full bool, changed map[string]bool, graph *PkgGraph, err error) {
	if treeOID, tErr := resolveTreeOID(ctx, gitx.New(dir), opt.CommitOID); tErr == nil {
		graph, _, _ = g.loadGraph(ctx, dir, treeOID)
	}
	if opt.Full {
		return []string{"./..."}, true, g.changedPkgArgSet(ctx, dir, opt, graph), graph, nil
	}
	if len(opt.Scope) > 0 {
		return normalizePkgScope(opt.Scope), false, g.changedPkgArgSet(ctx, dir, opt, graph), graph, nil
	}
	if strings.TrimSpace(opt.BaseOID) == "" {
		return []string{"./..."}, true, g.changedPkgArgSet(ctx, dir, opt, graph), graph, nil
	}
	sc, err := g.Scope(ctx, dir, opt.BaseOID, cmp.Or(opt.CommitOID, "HEAD"))
	if err != nil {
		return nil, false, nil, graph, err
	}
	if opt.Changed != nil {
		changed = pkgSliceToSet(normalizePkgScope(opt.Changed))
	} else {
		changed = pkgSliceToSet(sc.Changed)
	}
	return sc.Packages, sc.Full, changed, graph, nil
}

func (g *Gate) changedPkgArgSet(ctx context.Context, dir string, opt RunOptions, graph *PkgGraph) map[string]bool {
	if opt.Changed != nil {
		return pkgSliceToSet(normalizePkgScope(opt.Changed))
	}
	if strings.TrimSpace(opt.BaseOID) == "" {
		if len(opt.Scope) > 0 {
			return pkgSliceToSet(normalizePkgScope(opt.Scope))
		}
		return nil
	}
	if graph == nil {
		return nil
	}
	names, err := gitx.New(dir).DiffNames(ctx, opt.BaseOID, cmp.Or(opt.CommitOID, "HEAD"))
	if err != nil {
		return nil
	}
	// Only the package a file lives in counts for the R21 slow limit; importing packages run under Scope alone.
	return pkgSliceToSet(directChangedPkgs(graph, names))
}

func pkgSliceToSet(pkgs []string) map[string]bool {
	out := make(map[string]bool, len(pkgs))
	for _, p := range pkgs {
		out[p] = true
	}
	return out
}

func normalizePkgScope(scope []string) []string {
	out := make([]string, 0, len(scope))
	for _, s := range scope {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if s != "." && s != "./..." && !strings.HasPrefix(s, "./") {
			s = "./" + strings.TrimPrefix(filepath.ToSlash(s), "/")
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out
}

func runBuildAndVet(ctx context.Context, dir string, budget int, full bool, pkgs []string) (string, error) {
	targets := pkgs
	if full || len(targets) == 0 {
		targets = []string{"./..."}
	}
	pFlag := "-p=" + strconv.Itoa(max(1, budget))
	buildArgs := append([]string{"build", pFlag}, targets...)
	out1, err := runGoCmd(ctx, dir, budget, buildArgs...)
	if err != nil {
		return out1, fmt.Errorf("gate: go build: %w", err)
	}
	vetArgs := append([]string{"vet", pFlag}, targets...)
	out2, err := runGoCmd(ctx, dir, budget, vetArgs...)
	combined := joinNonEmpty(out1, out2)
	if err != nil {
		return combined, fmt.Errorf("gate: go vet: %w", err)
	}
	return combined, nil
}

func (g *Gate) executeGoTests(ctx context.Context, rc goRunCtx) Result {
	limit := loadScaledLimit(ctx, slowLimitOrDefault(rc.opt.SlowLimit))
	uncached, cachedTimings, stampKeys := g.filterStamps(ctx, rc)
	timings := slices.Clone(cachedTimings)
	var testErr error
	if len(uncached) > 0 {
		ranTimings, testOut, err := g.runAndParseGoTest(ctx, rc, uncached, stampKeys)
		if testOut != "" {
			if rc.outBuf.Len() > 0 {
				rc.outBuf.WriteByte('\n')
			}
			rc.outBuf.WriteString(testOut)
		}
		timings = append(timings, ranTimings...)
		testErr = err
	}
	slices.SortFunc(timings, func(a, b PackageTiming) int { return cmp.Compare(a.Package, b.Package) })
	if testErr != nil || hasFailedTiming(timings) {
		if testErr == nil {
			testErr = errors.New("gate: package tests failed")
		}
		return Result{Passed: false, Full: rc.full, Packages: rc.pkgs, Timings: timings, Output: rc.outBuf.String(), Err: testErr}
	}
	res := Result{
		Passed:       true,
		Full:         rc.full,
		Packages:     rc.pkgs,
		Timings:      timings,
		SlowPackages: slowPackages(rc, limit, timings),
		Output:       rc.outBuf.String(),
	}
	var err error
	if res.SlowerTests, err = g.slowerTests(ctx, rc, timings); err != nil {
		res.Warnings = append(res.Warnings, err.Error())
	}
	return res
}

func (g *Gate) filterStamps(ctx context.Context, rc goRunCtx) (uncached []string, cached []PackageTiming, keys map[string]string) {
	if rc.full {
		return []string{"./..."}, nil, make(map[string]string)
	}
	keys = g.packageStampKeys(ctx, rc.dir, rc.opt.CommitOID, rc.graph, rc.pkgs)
	for _, pkg := range rc.pkgs {
		if key, ok := keys[pkg]; ok {
			if st, hit := g.readStamp(key); hit && st.Passed {
				cached = append(cached, PackageTiming{Package: pkg, Elapsed: st.Duration, Cached: true, Passed: true})
				continue
			}
		}
		uncached = append(uncached, pkg)
	}
	return uncached, cached, keys
}

type goTestEvent struct {
	Action  string  `json:"Action"`
	Package string  `json:"Package"`
	Test    string  `json:"Test"`
	Elapsed float64 `json:"Elapsed"`
	Output  string  `json:"Output"`
}

func (g *Gate) runAndParseGoTest(ctx context.Context, rc goRunCtx, pkgs []string, stampKeys map[string]string) ([]PackageTiming, string, error) {
	timings, textOut, runErr := streamGoTestJSON(ctx, rc.dir, rc.budget, rc.budget, pkgs, rc.graph)
	if ctx.Err() == nil {
		g.writePassingStamps(timings, stampKeys)
	}
	return timings, textOut, runErr
}

// streamGoTestJSON parses `go test -json` directly from stdout with no byte cap, keeping a bounded diagnostic tail.
func streamGoTestJSON(ctx context.Context, dir string, gomaxprocs, p int, pkgs []string, graph *PkgGraph) ([]PackageTiming, string, error) {
	args := append([]string{"test", "-json", "-count=1", "-p=" + strconv.Itoa(max(1, p))}, pkgs...)
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	cmd.Env = goCommandEnv(gomaxprocs)
	cmd.WaitDelay = proc.ExecWaitDelay
	proc.OwnGroup(cmd) // a cancelled rung kills the test binaries too, not only the go driver
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, "", err
	}
	stderr := newTailCap(maxGateDiagBytes)
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, "", err
	}
	byPkg, order, diag := scanGoTestJSON(stdout, graph)
	runErr := cmd.Wait()
	if s := strings.TrimSpace(stderr.String()); s != "" {
		diag = joinNonEmpty(diag, s)
	}
	return finalizeTimings(byPkg, order, pkgs, runErr != nil), diag, runErr
}

func scanGoTestJSON(r io.Reader, graph *PkgGraph) (map[string]*PackageTiming, []string, string) {
	byPkg := make(map[string]*PackageTiming)
	var order []string
	diag := newTailCap(maxGateDiagBytes)
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			consumeGoTestLine(string(line), byPkg, &order, graph, diag)
		}
		if err != nil {
			break
		}
	}
	return byPkg, order, strings.TrimRight(diag.String(), "\n")
}

func consumeGoTestLine(line string, byPkg map[string]*PackageTiming, order *[]string, graph *PkgGraph, diag *tailCap) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return
	}
	var ev goTestEvent
	if err := json.Unmarshal([]byte(trimmed), &ev); err != nil || ev.Action == "" {
		_, _ = diag.Write([]byte(line))
		return
	}
	if ev.Output != "" {
		_, _ = diag.Write([]byte(ev.Output))
	}
	if ev.Test != "" || ev.Package == "" {
		return
	}
	recordPkgEvent(byPkg, order, graph, ev)
}

// tailCap retains the last max bytes written to it so failure traces survive arbitrarily large test streams.
type tailCap struct {
	max int
	buf []byte
}

func newTailCap(maxBytes int) *tailCap { return &tailCap{max: maxBytes} }

func (t *tailCap) Write(p []byte) (int, error) {
	n := len(p)
	if t.max <= 0 {
		return n, nil
	}
	if len(p) >= t.max {
		t.buf = append(t.buf[:0], p[len(p)-t.max:]...)
		return n, nil
	}
	if over := len(t.buf) + len(p) - t.max; over > 0 {
		copy(t.buf, t.buf[over:])
		t.buf = t.buf[:len(t.buf)-over]
	}
	t.buf = append(t.buf, p...)
	return n, nil
}

func (t *tailCap) String() string { return string(t.buf) }

func (g *Gate) writePassingStamps(timings []PackageTiming, stampKeys map[string]string) {
	now := time.Now().UTC()
	for _, t := range timings {
		if !t.Passed || t.Failed {
			continue
		}
		if key := stampKeys[t.Package]; key != "" {
			_ = g.writeStamp(Stamp{Key: key, Passed: true, Duration: t.Elapsed, At: now})
		}
	}
}

func recordPkgEvent(byPkg map[string]*PackageTiming, order *[]string, graph *PkgGraph, ev goTestEvent) {
	if ev.Action != "pass" && ev.Action != "fail" && ev.Action != "skip" {
		return
	}
	pkgKey := mapImportToPkgArg(graph, ev.Package)
	pt, exists := byPkg[pkgKey]
	if !exists {
		pt = &PackageTiming{Package: pkgKey}
		byPkg[pkgKey] = pt
		*order = append(*order, pkgKey)
	}
	pt.Elapsed = time.Duration(ev.Elapsed * float64(time.Second))
	switch ev.Action {
	case "pass":
		pt.Passed = !pt.Failed
	case "fail":
		pt.Failed = true
		pt.Passed = false
	}
}

func finalizeTimings(byPkg map[string]*PackageTiming, order, requested []string, runFailed bool) []PackageTiming {
	out := make([]PackageTiming, 0, max(len(order), len(requested)))
	for _, k := range order {
		out = append(out, *byPkg[k])
	}
	for _, req := range requested {
		if req == "./..." {
			continue
		}
		if _, ok := byPkg[req]; !ok {
			out = append(out, PackageTiming{Package: req, Failed: runFailed, Passed: false})
		}
	}
	return out
}

func mapImportToPkgArg(graph *PkgGraph, importPath string) string {
	if graph != nil {
		if info, ok := graph.Packages[importPath]; ok {
			return toPkgArg(info.Dir)
		}
	}
	return importPath
}

// slowPackages are the changed packages whose tests ran over limit; they are reported, never refused (R21).
func slowPackages(rc goRunCtx, limit time.Duration, timings []PackageTiming) []PackageTiming {
	var slow []PackageTiming
	for _, pt := range timings {
		if pt.Elapsed > limit && isChangedTiming(pt.Package, rc.changed, rc.graph) {
			slow = append(slow, pt)
		}
	}
	return slow
}

func isChangedTiming(pkg string, changed map[string]bool, graph *PkgGraph) bool {
	if changed == nil {
		return true
	}
	if changed[pkg] {
		return true
	}
	if graph != nil {
		if info, ok := graph.Packages[pkg]; ok {
			return changed[toPkgArg(info.Dir)]
		}
	}
	return false
}

// A package's edited tests count as longer past both a quarter and a second over its time at the lane's base (R41).
const (
	testGrowthRatio = 1.25
	testGrowthFloor = time.Second
)

// slowerTests names packages with edited test files that ran longer than their stamp at base; no stamp, no finding.
// The time is the whole package's, so a slower non-test file in the same package counts too.
func (g *Gate) slowerTests(ctx context.Context, rc goRunCtx, timings []PackageTiming) ([]string, error) {
	if rc.graph == nil || rc.opt.BaseOID == "" {
		return nil, nil
	}
	names, err := gitx.New(rc.dir).DiffNames(ctx, rc.opt.BaseOID, cmp.Or(rc.opt.CommitOID, "HEAD"))
	if err != nil {
		return nil, fmt.Errorf("R41 test-time check skipped: %w", err)
	}
	names = slices.DeleteFunc(names, func(p string) bool { return !strings.HasSuffix(p, "_test.go") })
	if len(names) == 0 {
		return nil, nil
	}
	base := g.packageStampKeys(ctx, rc.dir, rc.opt.BaseOID, rc.graph, directChangedPkgs(rc.graph, names))
	load := float64(loadScaledLimit(ctx, time.Second)) / float64(time.Second) // the R21 load factor, 1 when idle
	var out []string
	for _, pt := range timings {
		st, hit := g.readStamp(base[pt.Package])
		if !hit || !st.Passed {
			continue
		}
		allowed := max(time.Duration(float64(st.Duration)*testGrowthRatio), st.Duration+testGrowthFloor)
		if pt.Elapsed > time.Duration(float64(allowed)*load) {
			out = append(out, fmt.Sprintf("%s (%s, was %s)", pt.Package,
				pt.Elapsed.Round(time.Millisecond), st.Duration.Round(time.Millisecond)))
		}
	}
	return out, nil
}

// maxLoadScaledLimit is R21's 15s ceiling; load scaling never lifts a limit past it.
const maxLoadScaledLimit = 15 * time.Second

// loadScaledLimit scales limit by load per CPU above 1, capped at maxLoadScaledLimit; never lowers it.
func loadScaledLimit(ctx context.Context, limit time.Duration) time.Duration {
	_, load, err := proc.QuietMachine(ctx, 0)
	if perCPU := load / float64(runtime.NumCPU()); err == nil && perCPU > 1 {
		return max(limit, min(time.Duration(float64(limit)*perCPU), maxLoadScaledLimit))
	}
	return limit
}

func slowLimitOrDefault(d time.Duration) time.Duration {
	if d <= 0 {
		return DefaultSlowPackageLimit
	}
	return d
}

func hasFailedTiming(timings []PackageTiming) bool {
	return slices.ContainsFunc(timings, func(t PackageTiming) bool { return t.Failed })
}

func runNonGoFallback(ctx context.Context, dir string, budget int, full bool) Result {
	var cmdStr string
	switch {
	case hasFile(dir, "Cargo.toml"):
		cmdStr = "cargo test"
	case hasFile(dir, "package.json"):
		cmdStr = "npm test"
	case hasFile(dir, "pyproject.toml"):
		cmdStr = "pytest"
	default:
		return Result{Full: full, Err: fmt.Errorf("gate: no supported toolchain found in %s", dir)}
	}
	out, err := runShellCmd(ctx, dir, budget, cmdStr)
	return Result{Passed: err == nil, Full: full, Output: out, Err: err}
}

func runShellCmd(ctx context.Context, dir string, budget int, cmdStr string) (string, error) {
	fields := strings.Fields(cmdStr)
	var cmd *exec.Cmd
	if len(fields) > 0 && !strings.ContainsAny(cmdStr, "|&;<>()$`\\\"'\n") {
		cmd = exec.CommandContext(ctx, fields[0], fields[1:]...)
	} else if bash, err := exec.LookPath("bash"); err == nil {
		cmd = exec.CommandContext(ctx, bash, "-o", "pipefail", "-c", cmdStr)
	} else {
		cmd = exec.CommandContext(ctx, "sh", "-c", cmdStr)
	}
	cmd.Dir = dir
	cmd.Env = goCommandEnv(budget)
	cmd.WaitDelay = proc.ExecWaitDelay
	proc.OwnGroup(cmd)
	out, err := proc.CombinedOutputCapped(cmd)
	return strings.TrimRight(string(out), "\n"), err
}

func runGoCmd(ctx context.Context, dir string, gomaxprocs int, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	cmd.Env = goCommandEnv(gomaxprocs)
	cmd.WaitDelay = proc.ExecWaitDelay
	proc.OwnGroup(cmd)
	out, err := proc.CombinedOutputCapped(cmd)
	return strings.TrimRight(string(out), "\n"), err
}

func goCommandEnv(gomaxprocs int) []string {
	env := slices.DeleteFunc(proc.GitEnv(), func(kv string) bool {
		return proc.EnvHasPrefix(kv, "PWD=") || proc.EnvHasPrefix(kv, "GOFLAGS=") || proc.EnvHasPrefix(kv, "GOMAXPROCS=")
	})
	env = append(env, "GOFLAGS="+defaultGoFlags)
	if gomaxprocs > 0 {
		env = append(env, "GOMAXPROCS="+strconv.Itoa(gomaxprocs))
	}
	return env
}

func hasFile(dir, name string) bool {
	st, err := os.Stat(filepath.Join(dir, name))
	return err == nil && !st.IsDir()
}

func joinNonEmpty(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + "\n" + b
	}
}
