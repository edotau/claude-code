package worktree

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	verifyinspect "github.com/edotau/claude-code/internal/agent/inspect"
	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// goPkg is the slice of `go list -json` the gate reads.
type goPkg struct {
	ImportPath, Dir                             string
	Imports, TestImports, XTestImports          []string
	EmbedFiles, TestEmbedFiles, XTestEmbedFiles []string
	TestGoFiles, XTestGoFiles                   []string
}

// scopedGoGate builds the land gate: build and vet all, test the nChanged changed packages and their direct importers.
func scopedGoGate(ctx context.Context, dir, base string) (cmd string, pkgs []string, nChanged int, sc gateScope, err error) {
	out, err := runGit(ctx, dir, nil, "diff", "--name-only", "-z", "--no-renames", base+"...HEAD")
	if err != nil {
		return "", nil, 0, sc, fmt.Errorf("git diff %s...HEAD: %w (%s)", base, err, gitErrorDetail(err))
	}
	list, err := listPackages(ctx, dir)
	if err != nil {
		return "", nil, 0, sc, err
	}
	// go list reports absolute package dirs
	abs, err := filepath.Abs(dir)
	if err == nil {
		// ...with symlinks resolved (macOS /var -> /private/var)
		abs, err = filepath.EvalSymlinks(abs)
	}
	if err != nil {
		return "", nil, 0, sc, err
	}
	changed, full := changedPackages(list, abs, string(out))
	if full {
		return fullGoGate, nil, 0, sc, nil
	}
	set := reverseDeps(list, abs, changed)
	for p := range set {
		pkgs = append(pkgs, p)
	}
	slices.Sort(pkgs)
	for p := range changed {
		if set[p] {
			nChanged++
		}
	}
	return scopedGateCommand(pkgs), pkgs, nChanged, gateScope{Changed: changed, Tested: set, Scoped: true}, nil
}

// changedPackages maps NUL-separated changed files to their package dirs; full is true when the whole suite must run.
func changedPackages(list []goPkg, abs, names string) (changed map[string]bool, full bool) {
	changed, src := map[string]bool{}, cachedReader()
	for _, f := range textutil.SplitNUL(names) {
		switch f {
		case "go.mod", "go.sum", "Makefile":
			return nil, true
		default:
			owners := filePackages(list, abs, f, src)
			// .go: build covers deletions
			if len(owners) == 0 && !strings.HasSuffix(f, ".md") && !strings.HasSuffix(f, ".go") {
				// an unowned non-markdown file may feed any test
				return nil, true
			}
			for _, p := range owners {
				changed[p] = true
			}
		}
	}
	return changed, false
}

// scopedGateCommand renders the build, vet and test command line scoped to pkgs.
func scopedGateCommand(pkgs []string) string {
	args := mapStrings(pkgs, func(p string) string { return textutil.QuoteSH("./" + p) })
	// a bare `go test` runs the root dir and fails when it has no Go files
	if len(args) == 0 {
		return "go build ./... && go vet ./..."
	}
	list := strings.Join(args, " ")
	return "go build " + list + " && go vet " + list + " && go test " + list
}

// fullGoGate runs uncached so every package line carries its time for the R21 check (like scopeTests).
const fullGoGate = "go build ./... && go vet ./... && go test -count=1 ./..."

// filePackages maps a changed file to its package dir; a non-Go file also to packages embedding it or tests naming it.
func filePackages(list []goPkg, abs, f string, src func(string) (string, bool)) []string {
	var out []string
	dir, isGo := filepath.Dir(f), strings.HasSuffix(f, ".go")
	p := goPkgOf(abs, dir)
	if p == "." && dir != "." && !isGo && !strings.Contains("/"+f, "/testdata/") {
		// a subdir's non-Go file is not the root package's unless testdata, embed or a test names it
		p = ""
	}
	if p != "" {
		out = append(out, p)
	}
	if isGo {
		return out
	}
	for _, p := range list {
		if r, err := filepath.Rel(abs, p.Dir); err == nil && refersTo(p, filepath.ToSlash(r), f, src) {
			out = append(out, filepath.ToSlash(r))
		}
	}
	return out
}

// refersTo reports whether p (at repo-relative r) embeds f or has a test file mentioning f or its directory.
func refersTo(p goPkg, r, f string, src func(string) (string, bool)) bool {
	for _, e := range slices.Concat(p.EmbedFiles, p.TestEmbedFiles, p.XTestEmbedFiles) {
		if path.Join(r, filepath.ToSlash(e)) == f {
			return true
		}
	}
	d := path.Dir(f)
	for _, t := range slices.Concat(p.TestGoFiles, p.XTestGoFiles) {
		b, ok := src(filepath.Join(p.Dir, t))
		// unreadable: assume it refers
		if !ok || strings.Contains(b, f) || d != "." && strings.Contains(b, d) {
			return true
		}
	}
	return false
}

// cachedReader returns a file reader that reads each path once; ok is false for an unreadable file.
func cachedReader() func(string) (string, bool) {
	type res struct {
		b  string
		ok bool
	}
	seen := map[string]res{}
	return func(p string) (string, bool) {
		if r, hit := seen[p]; hit {
			return r.b, r.ok
		}
		b, err := os.ReadFile(p)
		seen[p] = res{string(b), err == nil}
		return seen[p].b, err == nil
	}
}

// listPackages runs `go list -e -json ./...` in dir and decodes its package stream.
func listPackages(ctx context.Context, dir string) ([]goPkg, error) {
	// only the goPkg fields: the full -json record (Deps, GoFiles, …) is several times larger to emit and decode
	fields := "-json=ImportPath,Dir,Imports,TestImports,XTestImports,EmbedFiles,TestEmbedFiles,XTestEmbedFiles,TestGoFiles,XTestGoFiles"
	c := exec.CommandContext(ctx, "go", "list", "-e", fields, "./...")
	// an inherited PWD naming dir through a symlink makes Dir unresolved; callers compare against EvalSymlinks(dir)
	c.Dir, c.Env = dir, slices.DeleteFunc(gateEnv(), func(kv string) bool { return strings.HasPrefix(kv, "PWD=") })
	raw, err := c.Output()
	if err != nil {
		return nil, fmt.Errorf("go list ./...: %w (%s)", err, gitErrorDetail(err))
	}
	var pkgs []goPkg
	for dec := json.NewDecoder(bytes.NewReader(raw)); ; {
		var p goPkg
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			return pkgs, nil
		} else if err != nil {
			return nil, fmt.Errorf("go list ./...: %w", err)
		}
		pkgs = append(pkgs, p)
	}
}

// reverseDeps returns the changed packages that exist plus those importing one directly (non-test or test imports).
func reverseDeps(list []goPkg, dir string, changed map[string]bool) map[string]bool {
	// import path -> repo-relative dir
	rel := map[string]string{}
	for _, p := range list {
		if r, err := filepath.Rel(dir, p.Dir); err == nil {
			rel[p.ImportPath] = filepath.ToSlash(r)
		}
	}
	hit := func(imps []string) bool {
		return slices.ContainsFunc(imps, func(i string) bool { return changed[rel[i]] })
	}
	out := map[string]bool{}
	for _, p := range list {
		if r := rel[p.ImportPath]; changed[r] || hit(p.Imports) || hit(p.TestImports) || hit(p.XTestImports) {
			out[r] = true
		}
	}
	return out
}

// goPkgOf returns the nearest existing directory at or above rel under dir that holds .go files, or "".
func goPkgOf(dir, rel string) string {
	for rel != "" && rel != "/" {
		if ents, err := os.ReadDir(filepath.Join(dir, rel)); err == nil && slices.ContainsFunc(ents, isGoFile) {
			return filepath.ToSlash(rel)
		}
		if rel == "." {
			break
		}
		rel = filepath.Dir(rel)
	}
	return ""
}

func isGoFile(e os.DirEntry) bool { return !e.IsDir() && strings.HasSuffix(e.Name(), ".go") }

// chooseVerifyGate picks the post-integration gate: noVerify skips it, an explicit verify wins, else it is detected.
func chooseVerifyGate(worktreePath, verify string, noVerify bool) (gate, source string, err error) {
	if noVerify {
		return "", "", nil
	}
	if verify != "" {
		return verify, "flag", nil
	}
	gate, source = detectVerifyGate(worktreePath)
	if gate == "" {
		return "", "", errors.New(`no verification gate found — pass --verify "<cmd>" or --no-verify`)
	}
	return gate, source, nil
}

// detectVerifyGate finds a suite-wide gate: Makefile test, go.mod, pyproject/setup.cfg, package.json, Cargo.toml.
func detectVerifyGate(dir string) (gate, source string) {
	if hasMakeTarget(filepath.Join(dir, "Makefile"), "test") {
		return "make test", "Makefile"
	}
	if paths.FileExists(filepath.Join(dir, "go.mod")) {
		return fullGoGate, "go.mod"
	}
	if paths.FileExists(filepath.Join(dir, "pyproject.toml")) || paths.FileExists(filepath.Join(dir, "setup.cfg")) {
		return "(" + venvPython(dir) + "pytest)", "pyproject"
	}
	if hasNPMTestScript(filepath.Join(dir, "package.json")) {
		return "npm test", "package.json"
	}
	if paths.FileExists(filepath.Join(dir, "Cargo.toml")) {
		return "cargo build && cargo test", "Cargo.toml"
	}
	return "", ""
}

// pytestNoTestsExit is pytest's exit code for an empty collection.
const pytestNoTestsExit = 5

// errNoTests fails a lane that changed a .py file yet collected no tests.
var errNoTests = errors.New("verify: no tests collected")

// emptyPytest settles pytest's empty-collection exit: fails on a lane .py or pytest-config change, else passes.
func emptyPytest(ctx context.Context, dir, base string, err error, out io.Writer) error {
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != pytestNoTestsExit {
		return err
	}
	if base == "" {
		return errNoTests
	}
	names, gitErr := runGit(ctx, dir, nil, "diff", "--name-only", "-z", "--no-renames", base+"...HEAD")
	isPy := func(f string) bool {
		return strings.HasSuffix(f, ".py") || slices.Contains([]string{"pyproject.toml", "setup.cfg", "pytest.ini", "tox.ini"}, path.Base(f))
	}
	if gitErr != nil || slices.ContainsFunc(textutil.SplitNUL(string(names)), isPy) {
		return errNoTests
	}
	fmt.Fprintln(out, "verify: no tests collected (no .py or pytest-config change in the lane); passing")
	return nil
}

// hasMakeTarget reports whether makefile declares a target named exactly target; a missing Makefile is "no target".
func hasMakeTarget(makefile, target string) bool {
	data, err := os.ReadFile(makefile)
	if err != nil {
		return false
	}
	return strings.Contains("\n"+string(data), "\n"+target+":")
}

// hasNPMTestScript reports whether pkgJSON declares a "test" script.
func hasNPMTestScript(pkgJSON string) bool {
	data, err := os.ReadFile(pkgJSON)
	if err != nil {
		return false
	}
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	if json.Unmarshal(data, &pkg) != nil {
		return false
	}
	_, ok := pkg.Scripts["test"]
	return ok
}

// ScopedVerifyGate renders the gate for dir's toolchain, limited to scope targets; source "none" when nothing fits.
func ScopedVerifyGate(dir string, scope []string, lintCheck bool) (gate, source string) {
	scoped, dirs, docs := scopeTargets(dir, scope)
	if scoped && len(dirs) == 0 {
		return docsGateOrNone(docs)
	}
	dirs, dropped := validGoScope(dir, dirs)
	if scoped && len(dirs) == 0 {
		gate, source = docsGateOrNone(docs)
		return notVerified(gate, dropped), source
	}
	gate, source = toolchainGate(dir, dirs)
	if source == "" { // code targets the toolchain cannot scope: docs checks alone would pass them unverified
		return "", "none"
	}
	// Only a Go module with an explicit lint target has a scoped lint check.
	if lintCheck && scopedLintAvailable(dir) {
		gate = lintLine(lintVerb(dirs)) + " && " + gate
	}
	if len(docs) > 0 {
		gate += " && " + docsScopeGate(docs)
	}
	return notVerified(gate, dropped), source
}

// notVerified prefixes gate with a stderr notice naming code targets no gate covers; "" gate stays "".
func notVerified(gate string, dropped []string) string {
	if len(dropped) == 0 || gate == "" {
		return gate
	}
	return "echo " + textutil.ShellQuote("verify: not verified (no gate for): "+strings.Join(dropped, ", ")) + " >&2; " + gate
}

// scopeTargets normalizes scope, splits docs; a deleted .go file stays a target, other deleted files map to their dir.
func scopeTargets(dir string, scope []string) (scoped bool, code, docs []string) {
	targets := normalizeScope(dir, scope)
	goMod := paths.FileExists(filepath.Join(dir, "go.mod"))
	for _, t := range targets {
		missing := filepath.Ext(t) != "" && !strings.HasSuffix(t, "...") && !paths.FileExists(filepath.Join(dir, t))
		switch {
		case strings.HasSuffix(t, ".md") && outsideTestdata(t) == t: // a testdata fixture is code input, not a doc
			if !missing {
				docs = append(docs, t)
			}
		case !missing:
			code = append(code, t)
		case goMod && strings.HasSuffix(t, ".go"):
			code = append(code, t)
		default:
			code = append(code, nearestExisting(dir, path.Dir(t)))
		}
	}
	return len(targets) > 0, code, docs
}

// nearestExisting climbs d to the closest ancestor (or itself) that exists under dir; "." at worst.
func nearestExisting(dir, d string) string {
	for d != "." && d != "/" && !paths.FileExists(filepath.Join(dir, d)) {
		d = path.Dir(d)
	}
	if strings.HasPrefix(d, "-") {
		return "./" + d // path.Dir dropped the ./ that keeps it from being read as an option
	}
	return d
}

// validGoScope maps targets to Go packages (goPackage), climbing a no-.go dir; dropped are targets with none.
func validGoScope(dir string, dirs []string) (out, dropped []string) {
	if len(dirs) == 0 || !paths.FileExists(filepath.Join(dir, "go.mod")) {
		return dirs, nil
	}
	for _, t := range dirs {
		d, ok := goWithFiles(dir, goPackage(dir, t))
		if !ok {
			dropped = append(dropped, t)
		} else if !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return out, dropped
}

// goWithFiles widens a .go target to its dir when ./dir would fail, and climbs a no-.go dir to one with Go files.
func goWithFiles(dir, d string) (string, bool) {
	d = outsideTestdata(d) // a fixture belongs to the package that owns its testdata
	if strings.HasSuffix(d, ".go") && !hasDirectGo(filepath.Join(dir, path.Dir(d))) {
		d = path.Dir(d)
	}
	up := goDir(d)
	for up != "." && noGo(filepath.Join(dir, up)) {
		up = path.Dir(up)
	}
	if up == "." && up != goDir(d) {
		return d, false // never climb to the module root: that is a whole-suite run
	}
	if up != goDir(d) {
		d = up
	}
	return d, !noGo(filepath.Join(dir, goDir(d)))
}

// goPackage: go.mod/go.sum is the module, a file its dir or package, a gone file's dir its nearest existing parent.
func goPackage(dir, d string) string {
	switch base := path.Base(d); {
	case base == "go.mod" || base == "go.sum":
		return "."
	case strings.HasSuffix(d, ".go"):
		if p := path.Dir(d); !paths.FileExists(filepath.Join(dir, d)) && !paths.FileExists(filepath.Join(dir, p)) {
			return nearestExisting(dir, p)
		}
		return d
	case isFile(filepath.Join(dir, d)):
		return path.Dir(d)
	case filepath.Ext(d) == "":
		return d // a directory scope stays as given, on disk or not
	}
	return nearestExisting(dir, d)
}

func outsideTestdata(t string) string {
	parts := strings.Split(t, "/")
	if i := slices.Index(parts, "testdata"); i >= 0 {
		return path.Join(append([]string{"."}, parts[:i]...)...)
	}
	return t
}

// hasDirectGo reports whether d itself (not a subdirectory) holds a .go file.
func hasDirectGo(d string) bool {
	entries, _ := os.ReadDir(d)
	return slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return !e.IsDir() && strings.HasSuffix(e.Name(), ".go") })
}

func isFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

// goDir is the directory holding target t: t itself, or its parent for a .go file.
func goDir(t string) string {
	if strings.HasSuffix(t, ".go") {
		return path.Dir(t)
	}
	return t
}

func scopedLintAvailable(dir string) bool {
	return paths.FileExists(filepath.Join(dir, "go.mod")) && hasMakeTarget(filepath.Join(dir, "Makefile"), "lint")
}

func docsGateOrNone(docs []string) (gate, source string) {
	if len(docs) == 0 {
		return "", "none"
	}
	return docsScopeGate(docs), "docs"
}

// noGo reports whether d exists with no .go file at or under it; go vet and test fail on such a pattern.
func noGo(d string) bool {
	if _, err := os.Stat(d); err != nil {
		return false
	}
	found := false
	_ = filepath.WalkDir(d, func(p string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() && strings.HasSuffix(p, ".go") {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return !found
}

// landBaseEnv carries the land's pinned target OID into the gate; unset, the lint compares against HEAD.
const landBaseEnv = "HARNESS_LAND_BASE"

// lintVerb is the lint set `make lint` runs, as the agent verb: the whole tree, or the scope's changes since the base.
func lintVerb(dirs []string) []string {
	argv := []string{"claude-code", "agents", "diff", "--check", "--gates", "lint"}
	if len(dirs) == 0 {
		return append(argv, "--all")
	}
	// a merged lane is committed, so HEAD alone shows no change
	argv = append(argv, "--base", lintBase)
	for _, d := range dirs {
		argv = append(argv, "--path", d)
	}
	return argv
}

// lintBase is the one word the gate shell expands: the pinned land base, else HEAD.
const lintBase = "${" + landBaseEnv + ":-HEAD}"

// lintLine renders the lint argv as gate shell words; only the value of --base stays expandable.
func lintLine(argv []string) string {
	words := mapStrings(argv, textutil.QuoteSH)
	for i, w := range argv {
		if w == lintBase && i > 0 && argv[i-1] == "--base" {
			words[i] = `"` + w + `"`
		}
	}
	return strings.Join(words, " ")
}

// normalizeScope slash-cleans scope targets ("."/"" = whole repo); a leading - stays a path, not an option.
func normalizeScope(dir string, scope []string) []string {
	var out []string
	for _, d := range scope {
		d = strings.TrimSuffix(strings.TrimPrefix(filepath.ToSlash(relativeScope(dir, strings.TrimSpace(d))), "./"), "/")
		if d == "" || d == "." {
			return nil
		}
		if strings.HasPrefix(d, "-") {
			d = "./" + d
		}
		out = append(out, d)
	}
	return out
}

// relativeScope makes an absolute scope dir inside dir (symlinks resolved on both) repo-relative; others pass through.
func relativeScope(dir, d string) string {
	if !filepath.IsAbs(d) {
		return d
	}
	for _, resolve := range []func(string) string{filepath.Clean, paths.Canon} {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return d
		}
		if r, err := filepath.Rel(resolve(abs), resolve(d)); err == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			return r
		}
	}
	return d
}

// scopeInRoot is scope with absolute dirs made root-relative, as git status gets it; one outside the root is an error.
func scopeInRoot(dir string, scope []string) ([]string, error) {
	out := make([]string, 0, len(scope))
	for _, d := range scope {
		r := relativeScope(dir, strings.TrimSpace(d))
		if filepath.IsAbs(r) {
			root, _ := filepath.Abs(dir)
			return nil, fmt.Errorf("--scope %s is outside the worktree root %s", d, paths.Canon(root))
		}
		out = append(out, r)
	}
	return out, nil
}

// scopedToolchains: manifest precedence; scopedOnly rows answer only a scoped call, as an unscoped one never had them.
var scopedToolchains = []struct {
	manifest   string
	found      func(string) bool
	gate       func(string, []string) string
	scopedOnly bool
}{
	{"go.mod", func(d string) bool { return paths.FileExists(filepath.Join(d, "go.mod")) },
		func(_ string, t []string) string { return goScopeGate(t) }, false},
	{"pyproject", func(d string) bool {
		return paths.FileExists(filepath.Join(d, "pyproject.toml")) || paths.FileExists(filepath.Join(d, "setup.cfg"))
	}, pythonTargetGate, false},
	{"package.json", func(d string) bool { return hasNPMTestScript(filepath.Join(d, "package.json")) }, npmTargetGate, false},
	{"Cargo.toml", func(d string) bool { return paths.FileExists(filepath.Join(d, "Cargo.toml")) }, cargoTargetGate, false},
	{"dotnet", func(d string) bool { return hasRootSuffix(d, ".sln", ".csproj") }, fixedFullGate("dotnet", "dotnet test"), true},
	{"pom.xml", func(d string) bool { return paths.FileExists(filepath.Join(d, "pom.xml")) }, fixedFullGate("maven", "mvn test"), true},
	{"build.gradle", func(d string) bool {
		return paths.FileExists(filepath.Join(d, "build.gradle")) || paths.FileExists(filepath.Join(d, "build.gradle.kts"))
	}, gradleTargetGate, true},
	{"Gemfile", func(d string) bool {
		b, e := os.ReadFile(filepath.Join(d, "Gemfile"))
		return e == nil && strings.Contains(string(b), "rspec")
	}, fixedFullGate("rspec", "rspec"), true},
	{"phpunit.xml", func(d string) bool {
		return paths.FileExists(filepath.Join(d, "phpunit.xml")) || paths.FileExists(filepath.Join(d, "phpunit.xml.dist"))
	}, fixedFullGate("phpunit", "phpunit"), true},
	{"CMakeLists.txt", func(d string) bool {
		return paths.FileExists(filepath.Join(d, "CMakeLists.txt")) && (paths.FileExists(filepath.Join(d, "CTestTestfile.cmake")) || paths.FileExists(filepath.Join(d, "build", "CTestTestfile.cmake")))
	}, ctestTargetGate, true},
}

// toolchainGate returns the first matching ecosystem's scoped gate; Makefile-only stays unchanged.
func toolchainGate(dir string, dirs []string) (gate, source string) {
	for _, row := range scopedToolchains {
		if !row.found(dir) || (len(dirs) == 0 && row.scopedOnly) {
			continue
		}
		if g := row.gate(dir, dirs); g != "" {
			return g, row.manifest
		}
		break // the first matching manifest answers, even with no gate
	}
	return "", ""
}

// npmScopeGate runs the package.json test script, passing dirs through as path arguments (jest/vitest style).
func npmScopeGate(dirs []string) string {
	if len(dirs) == 0 {
		return "npm test"
	}
	return "npm test -- " + shellQuoteAll(dirs)
}

// goPattern is a dir target as ./dir/..., a .go file as its package ./dir; "." is the whole module.
func goPattern(t string) string {
	switch {
	case t == ".":
		return "./..."
	case strings.HasSuffix(t, ".go"):
		if d := path.Dir(t); d != "." {
			return "./" + d
		}
		return "."
	}
	return "./" + t + "/..."
}

// goScopeGate builds, vets and tests the module-relative dirs; no dirs means the whole suite.
func goScopeGate(dirs []string) string {
	if len(dirs) == 0 {
		return fullGoGate
	}
	p := shellQuoteAll(mapStrings(dirs, goPattern))
	return "go build ./... && go vet " + p + " && go test " + p
}

// Pytest gates are subshells so rtk leaves them bare: rtk adds -q, which with addopts -q reads "No tests collected".

// isPytestStep reports whether the last command of step is a "(...pytest...)" subshell, whose exit 5 is pytest's.
func isPytestStep(step string) bool {
	s := strings.TrimSpace(step)
	if !strings.HasSuffix(s, ")") {
		return false
	}
	depth := 0
	for i := len(s) - 1; i >= 0; i-- { // the "(" matching the final ")" must open a whole command
		switch s[i] {
		case ')':
			depth++
		case '(':
			if depth--; depth == 0 {
				head := strings.TrimSpace(s[:i])
				return (head == "" || strings.HasSuffix(head, "&&")) && strings.Contains(s[i:], "pytest")
			}
		}
	}
	return false
}

// venvPython is the `-m` prefix of dir's .venv or venv interpreter, empty when it has neither.
func venvPython(dir string) string {
	for _, v := range []string{".venv", "venv"} {
		if paths.FileExists(filepath.Join(dir, v, "bin", "python")) {
			return v + "/bin/python -m "
		}
	}
	return ""
}

// pythonScopeGate runs pytest (and ruff when configured) over dirs, through its .venv or venv when it has one.
func pythonScopeGate(dir string, dirs []string) string {
	py := venvPython(dir)
	targets := shellQuoteAll(dirs)
	pytest := py + "pytest"
	if targets != "" {
		pytest += " " + targets
	}
	pytest = "(" + pytest + ")"
	if !hasRuffConfig(dir) {
		return pytest
	}
	if targets == "" {
		targets = "."
	}
	return py + "ruff check " + targets + " && " + pytest
}

// shellQuoteAll single-quotes each item for `bash -c` and joins them with spaces.
func shellQuoteAll(items []string) string {
	return strings.Join(mapStrings(items, textutil.ShellQuote), " ")
}

func mapStrings(in []string, f func(string) string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = f(s)
	}
	return out
}

// hasRuffConfig reports whether dir configures ruff via ruff.toml, .ruff.toml or a [tool.ruff] pyproject table.
func hasRuffConfig(dir string) bool {
	if paths.FileExists(filepath.Join(dir, "ruff.toml")) || paths.FileExists(filepath.Join(dir, ".ruff.toml")) {
		return true
	}
	data, err := os.ReadFile(filepath.Join(dir, "pyproject.toml"))
	return err == nil && hasRuffTable(string(data))
}

// hasRuffTable reports whether a TOML line is a [tool.ruff] or [tool.ruff.*] table header.
func hasRuffTable(toml string) bool {
	for line := range strings.SplitSeq(toml, "\n") {
		h := strings.TrimSpace(line)
		if strings.HasPrefix(h, "[tool.ruff]") || strings.HasPrefix(h, "[tool.ruff.") {
			return true
		}
	}
	return false
}

// runVerify runs cmdStr bare (the land tally parses it) under bash with pipefail; nonzero exit stops promotion.
func runVerify(ctx context.Context, workDir, cmdStr, base string, stdout, stderr io.Writer) error {
	if steps := independentGoSteps(cmdStr); len(steps) > 0 {
		if err := runVerify(ctx, workDir, steps[0], base, stdout, stderr); err != nil {
			return err
		}
		_, err := runTimed(ctx, gateAt{Dir: workDir, Base: base}, steps[1:], stdout, stderr)
		return err
	}
	cmd := exec.CommandContext(ctx, "bash", "-c", "set -o pipefail; "+cmdStr)
	cmd.Dir, cmd.Env = workDir, append(gateEnv(), landBaseEnv+"="+base)
	if bin, ok := laneBinary(ctx, workDir, cmdStr); ok {
		defer func() { _ = os.RemoveAll(bin) }()
		cmd.Env = append(cmd.Env, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	proc.TreeCancel(cmd, gateCancelGrace) // cancel stops the whole tree, including children in their own groups
	// orphans holding the output pipes must not block Wait after cancel
	cmd.WaitDelay = gateWaitDelay
	return cmd.Run()
}

// independentGoSteps recognizes a full build followed by at least two independent read-only Go gate steps.
func independentGoSteps(gate string) []string {
	steps := strings.Split(gate, " && ")
	if len(steps) < 3 || steps[0] != "go build ./..." {
		return nil
	}
	parsed, err := plans.VerifyArgv(gate)
	if err != nil || len(parsed) != len(steps) {
		return nil
	}
	tests := 0
	for _, step := range parsed[1:] {
		if len(step.Env) > 0 || !readOnlyGoStep(step.Argv) {
			return nil
		}
		if isGoTestStep(step.Argv) {
			tests++
		}
	}
	if tests > 1 {
		return nil // multiple test steps may depend on execution order or shared fixtures
	}
	return steps
}

func isGoTestStep(f []string) bool { return len(f) >= 2 && f[0] == "go" && f[1] == "test" }

// readOnlyGoStep admits flag-free go vet/test and review lint so custom steps with side effects stay sequential.
func readOnlyGoStep(f []string) bool {
	return len(f) >= 2 && f[0] == "go" && (f[1] == "vet" || f[1] == "test") && !slices.ContainsFunc(f[2:], func(a string) bool { return strings.HasPrefix(a, "-") }) ||
		len(f) >= 3 && slices.Equal(f[:3], []string{"claude-code", "review", "lint"})
}

// laneBinary builds the lane's claude-code for a gate step that calls it; a failure leaves the installed one on PATH.
func laneBinary(ctx context.Context, workDir, cmdStr string) (string, bool) {
	if !strings.Contains(cmdStr, "claude-code ") || !paths.FileExists(filepath.Join(workDir, "cmd", "claude-code", "main.go")) {
		return "", false
	}
	bin, err := os.MkdirTemp("", "lane-bin-")
	if err != nil {
		return "", false
	}
	b := exec.CommandContext(ctx, "go", "build", "-o", filepath.Join(bin, "claude-code"), "./cmd/claude-code")
	b.Dir, b.Env = workDir, gateEnv()
	if b.Run() != nil {
		_ = os.RemoveAll(bin)
		return "", false
	}
	return bin, true
}

var gateWaitDelay = 5 * time.Second

var gateCancelGrace = 2 * time.Second

// gateEnv is gitEnv minus the vault master key, with -buildvcs=false -trimpath in GOFLAGS (shared build-cache keys).
func gateEnv() []string {
	env := slices.DeleteFunc(gitEnv(), func(kv string) bool { return strings.HasPrefix(kv, "HARNESS_VAULT_KEY=") })
	return proc.GoFlagsEnv(env, "-buildvcs=false", "-trimpath")
}

// scopedGateSource prefixes the source of a gate scopeGate built from independent steps.
const scopedGateSource = "scoped go gate"

// gateStages orders a go gate (scoped or the full suite) as [build] then [vet, test]; any other gate is one stage.
func gateStages(gate, source string) [][]string {
	if !usesGateSlot(gate, source) {
		return [][]string{{gate}}
	}
	steps := strings.Split(gate, " && ")
	if len(steps) < 2 {
		return [][]string{steps}
	}
	return [][]string{steps[:1], steps[1:]}
}

// stepName is the stage label of a step: "go vet ./..." is "vet", anything else its first word.
func stepName(step string) string {
	f := strings.Fields(strings.TrimPrefix(step, "go "))
	if len(f) == 0 {
		return step
	}
	return f[0]
}

// gateAt is where a gate runs (Dir), the land base it compares against and the lane kept on a failure.
type gateAt struct{ Dir, Base, Lane string }

// runStages runs stages in order, a stage's steps concurrently; returns seconds per step, a failure names its stage.
func runStages(ctx context.Context, at gateAt, stages [][]string, stdout, stderr io.Writer) (map[string]float64, error) {
	secs := map[string]float64{}
	for _, steps := range stages {
		steps = uncachedGoSteps(at.Dir, steps, stdout, secs)
		durs, err := runTimed(ctx, at, steps, stdout, stderr)
		names := mapStrings(steps, stepName)
		for i, d := range durs {
			secs[names[i]] += d.Seconds()
		}
		if err != nil {
			return secs, fmt.Errorf("%s stage: %w", strings.Join(names, "+"), err)
		}
	}
	return secs, nil
}

// uncachedGoSteps only reuses package tests; repository-wide build and vet always execute at their actual scope.
func uncachedGoSteps(dir string, steps []string, out io.Writer, secs map[string]float64) []string {
	return slices.DeleteFunc(slices.Clone(steps), func(step string) bool {
		if !reuseGoGate(dir, [][]string{{step}}) {
			return false
		}
		fmt.Fprintln(out, "verify: stamp-reused (package tests only; build and vet still run)")
		secs["stamp-reused"] = 0
		return true
	})
}

// reuseGoGate only recognizes a single plain package-scoped Go test, never a wider build or vet command.
func reuseGoGate(dir string, stages [][]string) bool {
	if len(stages) != 1 || len(stages[0]) != 1 {
		return false
	}
	steps, err := plans.VerifyArgv(stages[0][0])
	if err != nil || len(steps) != 1 {
		return false
	}
	args := plainGoTest(steps[0])
	if len(args) == 0 {
		return false
	}
	key, err := verifyinspect.StampKeyer(dir, verifyinspect.GoStampGates) // one tree walk for the union and each package
	return err == nil && verifyinspect.FreshPackageStamps(args, key)
}

func plainGoTest(step plans.VerifyStep) []string {
	f := step.Argv
	if len(step.Env) > 0 || len(f) < 3 || f[0] != "go" || f[1] != "test" {
		return nil
	}
	if f[2] == "-count=1" { // scopeTests' uncached form still names only packages
		f = slices.Delete(slices.Clone(f), 2, 3)
		if len(f) < 3 {
			return nil
		}
	}
	for _, p := range f[2:] {
		if !strings.HasPrefix(p, "./") {
			return nil
		}
	}
	return f[2:]
}

type gateProof struct {
	pkgs []string
	key  string
	err  error
}

// gateProofBefore captures the exact Go test scope before validation, not arbitrary verify commands.
func gateProofBefore(ctx context.Context, req LandRequest, at gateAt, gate, source string) gateProof {
	if req.NoVerify || req.Verify != "" {
		return gateProof{}
	}
	pkgs, err := gateTestPackages(ctx, at.Dir, gate, source)
	if err != nil || len(pkgs) == 0 {
		return gateProof{err: err}
	}
	key, err := verifyinspect.ComputeStampKey(at.Dir, pkgs, verifyinspect.GoStampGates)
	return gateProof{pkgs: pkgs, key: key, err: err}
}

func gateTestPackages(ctx context.Context, dir, gate, source string) ([]string, error) {
	if gate == fullGoGate && (source == "go.mod" || strings.HasPrefix(source, scopedGateSource)) {
		return allGatePackages(ctx, dir)
	}
	if !strings.HasPrefix(source, scopedGateSource) {
		return nil, nil
	}
	steps, err := plans.VerifyArgv(gate)
	if err != nil {
		return nil, nil
	}
	var pkgs []string
	for _, step := range steps {
		pkgs = append(pkgs, plainGoTest(step)...)
	}
	slices.Sort(pkgs)
	return slices.Compact(pkgs), nil
}

func allGatePackages(ctx context.Context, dir string) ([]string, error) {
	list, err := listPackages(ctx, dir)
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(dir)
	if err == nil {
		abs, err = filepath.EvalSymlinks(abs)
	}
	if err != nil {
		return nil, err
	}
	pkgs := make([]string, 0, len(list))
	for _, p := range list {
		rel, err := filepath.Rel(abs, p.Dir)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("stamp: package outside gate directory: %s", p.Dir)
		}
		pkgs = append(pkgs, "./"+filepath.ToSlash(rel))
	}
	slices.Sort(pkgs)
	return slices.Compact(pkgs), nil
}

func (p gateProof) write(dir string, secs map[string]float64, stderr io.Writer) {
	if _, reused := secs["stamp-reused"]; reused {
		return
	}
	if p.err == nil && len(p.pkgs) > 0 {
		p.err = verifyinspect.WritePackageStamps(dir, p.pkgs, p.key)
	}
	if p.err != nil {
		fmt.Fprintf(stderr, "worktree land: warning: package stamps: %s\n", strings.Join(strings.Fields(p.err.Error()), " "))
	}
}

// gateFailure is one failing location parsed from gate output; file is empty when the line names none.
type gateFailure struct {
	File string `json:"file"`
	Line int    `json:"line"`
	Text string `json:"text"`
	// DiagnosticID is a short hash of file and normalized text (not line), unique within a run.
	DiagnosticID string `json:"diagnostic_id"`
}

// GateRun is a scoped gate's observed result: real exit (nil if it never ran), changed files, failures.
type GateRun struct {
	Gate    string   `json:"gate"`
	Source  string   `json:"source"`
	Exit    *int     `json:"exit"`
	Changed []string `json:"changed"`
	// ChangeIDs[i] is the short hash of Changed[i], so it moves when the file's content does.
	ChangeIDs []string      `json:"change_ids"`
	Failures  []gateFailure `json:"failures"`
}

const gateRunTimeout = 20 * time.Minute

var gateLocRe = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^\s*([^:\s][^:]*\.\w+):(\d+)(?::\d+)?:?\s*(.*)$`)
})

// RunScopedGate runs the scoped gate for dir once and returns code-observed exit, changed paths and failures.
func RunScopedGate(ctx context.Context, dir string, scope []string, lintCheck bool) (GateRun, error) {
	scope, err := scopeInRoot(dir, scope)
	if err != nil {
		return GateRun{Source: "none"}, err
	}
	gate, source := ScopedVerifyGate(dir, scope, lintCheck)
	if gate == "" {
		return GateRun{Source: source}, fmt.Errorf("no verification gate found in %s", dir)
	}
	ctx, cancel := context.WithTimeout(ctx, gateRunTimeout)
	defer cancel()
	return observeGate(ctx, dir, scope, gate, source)
}

// RunStaticGate is RunScopedGate without tests; a scope with no static check returns an empty Gate and no error.
func RunStaticGate(ctx context.Context, dir string, scope []string) (GateRun, error) {
	scoped, code, _ := scopeTargets(dir, scope)
	if scoped && len(code) == 0 {
		return GateRun{}, nil
	}
	gate, source := staticScopeGate(dir, code)
	if gate == "" {
		return GateRun{}, nil
	}
	return observeGate(ctx, dir, scope, gate, source)
}

// staticScopeGate is toolchainGate's non-test form; "" when the toolchain has only a test command or no Go is in scope.
func staticScopeGate(dir string, dirs []string) (gate, source string) {
	switch {
	case paths.FileExists(filepath.Join(dir, "go.mod")):
		scoped := len(dirs) > 0
		if dirs, _ = validGoScope(dir, dirs); scoped && len(dirs) == 0 {
			return "", ""
		}
		p := "./..."
		if scoped {
			p = shellQuoteAll(mapStrings(dirs, goPattern))
		}
		return "go build " + p + " && go vet " + p, "go.mod"
	case paths.FileExists(filepath.Join(dir, "Cargo.toml")): // cargo has no per-directory build: any scope builds the crate
		return "cargo build", "Cargo.toml"
	}
	return "", ""
}

// observeGate runs gate once under ctx, recording exit, changed paths and failures; Exit stays nil if it never ended.
func observeGate(ctx context.Context, dir string, scope []string, gate, source string) (GateRun, error) {
	var out bytes.Buffer
	err := runVerify(ctx, dir, gate, "", &out, &out)
	r := GateRun{Gate: gate, Source: source, Failures: []gateFailure{}}
	var ee *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return r, fmt.Errorf("gate did not finish: %w", ctx.Err())
	case err == nil:
		r.Exit = new(int)
	case errors.As(err, &ee) && ee.ExitCode() >= 0:
		code := ee.ExitCode()
		r.Exit = &code
		r.Failures = parseGateFailures(out.String())
	default:
		return r, err
	}
	var cerr error
	if r.Changed, cerr = gateChanged(ctx, dir, scope); cerr != nil {
		return r, cerr
	}
	r.ChangeIDs = mapStrings(r.Changed, func(c string) string { return shortID(c) })
	return r, nil
}

// shortID is the first 12 hex digits of the SHA-256 of the NUL-joined parts.
func shortID(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:6])
}

var gateNoiseRe = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`\b\d+(?:\.\d+)?(?:ms|s)\b|(?:/private)?/(?:tmp|var/folders)/[^ :]+(?::\d+){0,2}`)
})

// assignDiagnosticIDs stamps each failure; repeats of one file and text mix in their occurrence number (run-local).
func assignDiagnosticIDs(fails []gateFailure) {
	seen := map[string]int{}
	for i := range fails {
		first, _, _ := strings.Cut(fails[i].Text, "\n")
		key := fails[i].File + "\x00" + strings.TrimSpace(gateNoiseRe().ReplaceAllString(first, ""))
		n := seen[key]
		seen[key]++
		fails[i].DiagnosticID = shortID(key, strconv.Itoa(n))
	}
}

// parseGateFailures reads file:line: text lines; red output with none keeps its first FAIL (else last) line.
func parseGateFailures(out string) []gateFailure {
	fails := []gateFailure{}
	var last, firstFail string
	for line := range strings.SplitSeq(out, "\n") {
		if m := gateLocRe().FindStringSubmatch(line); m != nil {
			n, _ := strconv.Atoi(m[2])
			fails = append(fails, gateFailure{File: strings.TrimPrefix(m[1], "./"), Line: n, Text: strings.TrimSpace(m[3])})
		} else if t := strings.TrimSpace(line); t != "" {
			if last = t; firstFail == "" && strings.Contains(t, "FAIL") {
				firstFail = t
			}
		}
	}
	if len(fails) == 0 && last != "" {
		fails = append(fails, gateFailure{Text: cmp.Or(firstFail, last)})
	}
	assignDiagnosticIDs(fails)
	return fails
}

// gateChanged lists `<path> <hash|deleted>` for dirty files under scope (whole repo when empty).
func gateChanged(ctx context.Context, dir string, scope []string) ([]string, error) {
	probe := gitCmd(ctx, "rev-parse", "--is-inside-work-tree")
	probe.Dir = dir
	var pe *exec.ExitError
	if err := probe.Run(); errors.As(err, &pe) && pe.ExitCode() == 128 {
		return []string{}, nil // not a git repo: nothing is observable as changed
	} else if err != nil {
		return nil, fmt.Errorf("git rev-parse: %w", err)
	}
	args := []string{"status", "--porcelain", "-z", "--untracked-files=all"}
	if len(scope) > 0 {
		args = append(append(args, "--"), scope...)
	}
	cmd := gitCmd(ctx, args...)
	cmd.Dir = dir
	data, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git status: %w", err)
	}
	var ps []string
	recs := strings.Split(string(data), "\x00")
	for i := 0; i < len(recs); i++ {
		rec := recs[i]
		if len(rec) < 4 {
			continue
		}
		ps = append(ps, rec[3:])
		if strings.ContainsAny(rec[:2], "RC") {
			i++ // the rename source follows as its own record
		}
	}
	return gateStamps(ctx, dir, ps), nil
}

// gateStamps is gateStamp for each path, hashing the present ones in one git process; a refused batch goes per path.
func gateStamps(ctx context.Context, dir string, ps []string) []string {
	out := make([]string, len(ps))
	var batch []int
	var names []string
	for i, p := range ps {
		// --stdin-paths reads lines and C-unquotes a leading '"', so such paths go per path
		if _, err := os.Stat(filepath.Join(dir, p)); err != nil || strings.ContainsAny(p, "\n\r") || p[0] == '"' {
			out[i] = gateStamp(ctx, dir, p)
		} else {
			batch, names = append(batch, i), append(names, p)
		}
	}
	if len(batch) == 0 {
		return out
	}
	h := gitCmd(ctx, "hash-object", "--stdin-paths")
	h.Dir = dir
	h.Stdin = strings.NewReader(strings.Join(names, "\n") + "\n")
	sums, err := h.Output()
	lines := strings.Fields(string(sums))
	for k, i := range batch {
		if err == nil && len(lines) == len(batch) {
			out[i] = ps[i] + " " + lines[k]
		} else {
			out[i] = gateStamp(ctx, dir, ps[i])
		}
	}
	return out
}

// gateStamp is `<path> <hash>`, or `<path> deleted`; the bare path when hashing is refused.
func gateStamp(ctx context.Context, dir, p string) string {
	if _, err := os.Stat(filepath.Join(dir, p)); err != nil {
		return p + " deleted"
	}
	h := gitCmd(ctx, "hash-object", "--", p)
	h.Dir = dir
	if sum, err := h.Output(); err == nil {
		return p + " " + strings.TrimSpace(string(sum))
	}
	return p
}
