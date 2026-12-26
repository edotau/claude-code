package review

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/host"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/codegraph"
	"github.com/edotau/claude-code/internal/tools/codegraph/layers"
)

// VerifySchemaVersion is the versioned JSON schema emitted by VerifyReport.
const (
	VerifySchemaVersion = 1
	verifyOutputCap     = 4 << 10
)

// VerifyOptions configures one concurrent touched-scope (or full-repo) readiness gate run.
type VerifyOptions struct {
	Repo  string
	Base  string
	Paths []string
	All   bool
	Test  bool
}

// VerifyCheck records one check's pass/fail/skip outcome and bounded diagnostic tail.
type VerifyCheck struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	DurationMS int64  `json:"duration_ms"`
	Summary    string `json:"summary,omitempty"`
	Output     string `json:"output,omitempty"`
}

// VerifyReport aggregates all concurrent readiness checks in deterministic declaration order.
type VerifyReport struct {
	Schema     int           `json:"schema"`
	Repo       string        `json:"repo"`
	Scope      string        `json:"scope"`
	Passed     bool          `json:"passed"`
	Files      int           `json:"files"`
	DurationMS int64         `json:"duration_ms"`
	Checks     []VerifyCheck `json:"checks"`
	Note       string        `json:"note,omitempty"`
}

type verifyScope struct {
	root        string
	scope       string
	all         bool
	test        bool
	files       []string
	existing    []string
	goFiles     []string
	goPkgs      []string
	mdFiles     []string
	modsTouched bool
	layersHit   bool
}

// Verify discovers touched files (or full repo) and runs all applicable checks concurrently.
func Verify(ctx context.Context, opts VerifyOptions) (VerifyReport, error) {
	started := time.Now()
	sc, err := buildVerifyScope(ctx, opts)
	if err != nil {
		return VerifyReport{}, err
	}
	rep := VerifyReport{Schema: VerifySchemaVersion, Repo: sc.root, Scope: sc.scope, Files: len(sc.files)}
	if !sc.all && len(sc.files) == 0 {
		rep.Passed = true
		rep.Checks = []VerifyCheck{}
		rep.Note = "no changed files"
		rep.DurationMS = time.Since(started).Milliseconds()
		return rep, nil
	}
	runners := planVerifyRunners(sc)
	rep.Checks = make([]VerifyCheck, len(runners))
	var wg sync.WaitGroup
	for i, run := range runners {
		wg.Go(func() { rep.Checks[i] = run(ctx) })
	}
	wg.Wait()
	rep.Passed = true
	for _, c := range rep.Checks {
		if c.Status == "fail" {
			rep.Passed = false
			break
		}
	}
	rep.DurationMS = time.Since(started).Milliseconds()
	return rep, nil
}

func buildVerifyScope(ctx context.Context, opts VerifyOptions) (verifyScope, error) {
	root := strings.TrimSpace(opts.Repo)
	if root == "" {
		var err error
		if root, err = paths.RepoRoot(""); err != nil {
			return verifyScope{}, err
		}
	}
	sc := verifyScope{root: root, all: opts.All, test: opts.Test, scope: "all"}
	if opts.All {
		sc.goPkgs = []string{"./..."}
		sc.modsTouched = fsx.FileExists(filepath.Join(root, "mods", "tsconfig.json"))
		sc.layersHit = true
		return sc, nil
	}
	files, scopeName, err := discoverVerifyFiles(ctx, root, opts)
	if err != nil {
		return verifyScope{}, err
	}
	sc.files, sc.scope = files, scopeName
	classifyVerifyFiles(&sc)
	return sc, nil
}

func discoverVerifyFiles(ctx context.Context, root string, opts VerifyOptions) ([]string, string, error) {
	if len(opts.Paths) > 0 {
		return normalizeVerifyPaths(root, opts.Paths), "paths", nil
	}
	base := cmp.Or(strings.TrimSpace(opts.Base), "main")
	if all, err := ChangedSinceBase(ctx, root, base); err == nil {
		return all, "touched", nil
	}
	all, err := changedSinceRef(ctx, root, "HEAD")
	if err != nil {
		return nil, "", err
	}
	return all, "touched", nil
}

func normalizeVerifyPaths(root string, raw []string) []string {
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		if clean := strings.TrimSpace(p); clean != "" {
			out = append(out, repoRelPath(root, filepath.Clean(clean)))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func classifyVerifyFiles(sc *verifyScope) {
	pkgSet := map[string]bool{}
	for _, rel := range sc.files {
		if rel == "internal/assets/layers.toml" {
			sc.layersHit = true
		}
		if rel == "mods" || strings.HasPrefix(rel, "mods/") {
			sc.modsTouched = true
		}
		abs := filepath.Join(sc.root, rel)
		info, err := os.Stat(abs)
		if err != nil || info.IsDir() {
			continue
		}
		sc.existing = append(sc.existing, rel)
		if strings.HasSuffix(rel, ".go") {
			sc.goFiles = append(sc.goFiles, rel)
			pkgSet[goPkgTarget(rel)] = true
			sc.layersHit = true
		}
		if strings.HasSuffix(rel, ".md") {
			sc.mdFiles = append(sc.mdFiles, rel)
		}
	}
	for pkg := range pkgSet {
		sc.goPkgs = append(sc.goPkgs, pkg)
	}
	slices.Sort(sc.goPkgs)
}

func goPkgTarget(rel string) string {
	dir := filepath.ToSlash(filepath.Dir(rel))
	if dir == "." || dir == "" {
		return "."
	}
	return "./" + dir
}

func planVerifyRunners(sc verifyScope) []func(context.Context) VerifyCheck {
	var runs []func(context.Context) VerifyCheck
	if sc.all || len(sc.goFiles) > 0 {
		runs = append(runs, func(ctx context.Context) VerifyCheck { return checkGofmt(ctx, sc) })
	}
	if len(sc.goPkgs) > 0 {
		runs = append(runs,
			func(ctx context.Context) VerifyCheck {
				return runCmdCheck(ctx, "build", sc.root, "go", "build", "./...")
			},
			func(ctx context.Context) VerifyCheck { return checkGoVet(ctx, sc) },
		)
	}
	if sc.layersHit {
		runs = append(runs, func(ctx context.Context) VerifyCheck { return checkGraph(ctx, sc) })
	}
	if !sc.all && len(sc.existing) > 0 {
		runs = append(runs, func(ctx context.Context) VerifyCheck { return checkCaps(ctx, sc) })
	}
	if len(sc.mdFiles) > 0 {
		runs = append(runs, func(ctx context.Context) VerifyCheck { return checkMarkdown(ctx, sc) })
	}
	if sc.modsTouched && fsx.FileExists(filepath.Join(sc.root, "mods", "tsconfig.json")) {
		runs = append(runs, func(ctx context.Context) VerifyCheck { return checkModsTSC(ctx, sc) })
	}
	if sc.test && len(sc.goPkgs) > 0 {
		runs = append(runs, func(ctx context.Context) VerifyCheck { return checkGoTest(ctx, sc) })
	}
	return runs
}

func repoGoFiles(ctx context.Context, root string) ([]string, error) {
	files, err := proc.GitNUL(ctx, root, "--no-optional-locks", "ls-files", "--cached", "--others",
		"--exclude-standard", "--deduplicate", "-z", "--", "*.go")
	if err != nil {
		return nil, err
	}
	out := files[:0]
	for _, file := range files {
		info, err := os.Lstat(filepath.Join(root, file))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.Mode().IsRegular() {
			out = append(out, file)
		}
	}
	return out, nil
}

func checkGofmt(ctx context.Context, sc verifyScope) VerifyCheck {
	started := time.Now()
	files := sc.goFiles
	if sc.all {
		var err error
		files, err = repoGoFiles(ctx, sc.root)
		if err != nil {
			return VerifyCheck{Name: "gofmt", Status: "fail", Summary: err.Error(), DurationMS: time.Since(started).Milliseconds()}
		}
	}
	var output strings.Builder
	var err error
	for batch := range slices.Chunk(files, 512) {
		var out string
		out, err = execInDir(ctx, sc.root, "gofmt", append([]string{"-l", "--"}, batch...)...)
		output.WriteString(out)
		if err != nil {
			break
		}
	}
	out := output.String()
	c := VerifyCheck{Name: "gofmt", Status: "pass", DurationMS: time.Since(started).Milliseconds()}
	trimmed := strings.TrimSpace(out)
	if err != nil || trimmed != "" {
		c.Status = "fail"
		c.Summary = fmt.Sprintf("%d unformatted file(s)", len(strings.Split(trimmed, "\n")))
		c.Output = clipVerifyTail(trimmed)
		if err != nil && trimmed == "" {
			c.Summary = err.Error()
		}
	}
	return c
}

func checkGoVet(ctx context.Context, sc verifyScope) VerifyCheck {
	return runCmdCheck(ctx, "vet", sc.root, "go", append([]string{"vet"}, sc.goPkgs...)...)
}

func checkGoTest(ctx context.Context, sc verifyScope) VerifyCheck {
	return runCmdCheck(ctx, "test", sc.root, "go", append([]string{"test", "-race"}, sc.goPkgs...)...)
}

func checkGraph(ctx context.Context, sc verifyScope) VerifyCheck {
	started := time.Now()
	var targets []string
	if !sc.all {
		targets = sc.goPkgs
	}
	res, err := codegraph.NewService(paths.StateDir()).Query(ctx, graph.Query{
		Op: graph.OpCheck, Root: sc.root, Targets: targets,
	})
	c := VerifyCheck{Name: "graph", Status: "pass", DurationMS: time.Since(started).Milliseconds()}
	if err != nil {
		c.Status, c.Summary = "fail", err.Error()
		return c
	}
	if res.Check == nil || (res.Check.Clean && len(res.Check.Quality) == 0) {
		c.Summary = "clean"
		return c
	}
	c.Status = "fail"
	c.Summary = fmt.Sprintf("%d violation(s), %d finding(s)", len(res.Check.Violations), len(res.Check.Quality))
	c.Output = clipVerifyTail(layers.RenderCheckText(*res.Check, false))
	return c
}

func checkCaps(ctx context.Context, sc verifyScope) VerifyCheck {
	started := time.Now()
	findings, err := SimplifyFindings(ctx, sc.root, sc.existing)
	c := VerifyCheck{Name: "caps", Status: "pass", DurationMS: time.Since(started).Milliseconds()}
	if err != nil {
		c.Status, c.Summary = "fail", err.Error()
		return c
	}
	if len(findings) == 0 {
		c.Summary = fmt.Sprintf("%d file(s) clean", len(sc.existing))
		return c
	}
	lines := make([]string, 0, len(findings))
	for _, f := range findings {
		lines = append(lines, fmt.Sprintf("%s:%d %s [%s] %s", f.File, f.Line, f.Rule, f.Severity, f.Message))
	}
	c.Status = "fail"
	c.Summary = fmt.Sprintf("%d finding(s)", len(findings))
	c.Output = clipVerifyTail(strings.Join(lines, "\n"))
	return c
}

func checkMarkdown(ctx context.Context, sc verifyScope) VerifyCheck {
	bin := filepath.Join(sc.root, "bin", "mdsmith")
	if !fsx.FileExists(bin) {
		var err error
		if bin, err = exec.LookPath("mdsmith"); err != nil {
			return VerifyCheck{Name: "markdown", Status: "skip", Summary: "mdsmith not installed"}
		}
	}
	return runCmdCheck(ctx, "markdown", sc.root, bin, append([]string{"check"}, sc.mdFiles...)...)
}

func checkModsTSC(ctx context.Context, sc verifyScope) VerifyCheck {
	tsc, err := exec.LookPath("tsc")
	if err != nil {
		return VerifyCheck{Name: "mods", Status: "skip", Summary: "tsc not installed"}
	}
	args := []string{"--noEmit", "-p", filepath.Join("mods", "tsconfig.json")}
	types := filepath.Join("mods", ".claude-plugin", "types")
	if info, err := os.Stat(filepath.Join(sc.root, types)); err != nil || !info.IsDir() {
		common := gitCommonDir(sc.root)
		fallback := filepath.Join(filepath.Dir(common), types)
		if info, err := os.Stat(fallback); common == "" || err != nil || !info.IsDir() {
			return VerifyCheck{Name: "mods", Status: "skip", Summary: "mods/.claude-plugin/types not found"}
		}
		args = append(args, "--typeRoots", fallback)
	}
	return runCmdCheck(ctx, "mods", sc.root, tsc, args...)
}

func runCmdCheck(ctx context.Context, name, dir, bin string, args ...string) VerifyCheck {
	started := time.Now()
	out, err := execInDir(ctx, dir, bin, args...)
	c := VerifyCheck{Name: name, Status: "pass", DurationMS: time.Since(started).Milliseconds()}
	if err != nil {
		c.Status = "fail"
		c.Summary = firstLineOrErr(out, err)
		c.Output = clipVerifyTail(strings.TrimSpace(out))
	}
	return c
}

func execInDir(ctx context.Context, dir, bin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	home, _ := os.UserHomeDir()
	cmd.Dir, cmd.Env = dir, host.ToolEnv(home)
	raw, err := cmd.CombinedOutput()
	return string(raw), err
}

func firstLineOrErr(out string, err error) string {
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return err.Error()
}

func clipVerifyTail(s string) string {
	if len(s) <= verifyOutputCap {
		return s
	}
	cut := s[len(s)-verifyOutputCap:]
	if _, after, ok := strings.Cut(cut, "\n"); ok {
		return after
	}
	return cut
}
