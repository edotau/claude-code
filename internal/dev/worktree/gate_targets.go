package worktree

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// goTargetGate preserves the directory gate, but file scopes select packages and test declarations.
func goTargetGate(dir string, targets []string) string {
	if len(targets) == 0 {
		return goScopeGate(nil)
	}
	var pkgs, names []string
	onlyTests := true
	for _, t := range targets {
		p, tests, pure := goTarget(dir, t)
		if p == "" {
			continue
		}
		names = append(names, tests...)
		onlyTests = onlyTests && pure
		if !slices.Contains(pkgs, p) {
			pkgs = append(pkgs, p)
		}
	}
	if len(pkgs) == 0 {
		return ""
	}
	quoted := shellQuoteAll(pkgs)
	gate := "go build ./... && go vet " + quoted + " && go test " + quoted
	if onlyTests && len(names) > 0 {
		gate += " -run " + textutil.ShellQuote("^("+strings.Join(names, "|")+")$")
	}
	return gate
}

// goTarget maps a target to its package pattern; pure is true for a _test.go file declaring only Test* functions.
func goTarget(dir, target string) (pkg string, tests []string, pure bool) {
	if strings.HasSuffix(target, ".md") {
		return "", nil, false
	}
	pkg = target
	if strings.HasSuffix(target, ".go") {
		pkg = filepath.ToSlash(filepath.Dir(target))
		if strings.HasSuffix(target, "_test.go") {
			tests, pure = goTestNames(filepath.Join(dir, target))
		}
	} else if pkg == "..." {
		pkg = "./..."
	} else if !strings.HasSuffix(pkg, "/...") && !isGoImportPath(dir, pkg) {
		entries, _ := os.ReadDir(filepath.Join(dir, pkg))
		if !slices.ContainsFunc(entries, isGoFile) {
			pkg += "/..."
		}
	}
	if !isGoImportPath(dir, pkg) {
		pkg = "./" + strings.TrimPrefix(pkg, "./")
	}
	return pkg, tests, pure
}

// isGoImportPath reports a module path (first element has a dot) that is not a directory under dir.
func isGoImportPath(dir, p string) bool {
	first, _, _ := strings.Cut(p, "/")
	return strings.Contains(first, ".") && !strings.HasPrefix(first, ".") && !paths.FileExists(filepath.Join(dir, p))
}

// goTestNames lists a file's Test* functions; pure is false when it holds a helper, TestMain or other declaration.
func goTestNames(file string) (names []string, pure bool) {
	f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
	if err != nil {
		return nil, false
	}
	pure = true
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if gd, isGen := d.(*ast.GenDecl); isGen && gd.Tok == token.IMPORT {
			continue
		}
		if ok && fn.Recv == nil && fn.Name.Name != "TestMain" && strings.HasPrefix(fn.Name.Name, "Test") && len(fn.Name.Name) > 4 {
			names = append(names, regexp.QuoteMeta(fn.Name.Name))
		} else {
			pure = false
		}
	}
	return names, pure
}

func docsScopeGate(files []string) string {
	var gate strings.Builder
	gate.WriteString("claude-code agents diff --check --gates docs")
	for _, f := range files {
		gate.WriteString(" --path ")
		gate.WriteString(textutil.ShellQuote(f))
	}
	return gate.String()
}

func hasRootSuffix(dir string, suffixes ...string) bool {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		for _, s := range suffixes {
			if strings.HasSuffix(e.Name(), s) {
				return true
			}
		}
	}
	return false
}

// pythonTargetGate: tests and dirs as given, a source its importing tests; none, or a non-.py file, runs the full gate.
func pythonTargetGate(dir string, targets []string) string {
	if len(targets) == 0 {
		return pythonScopeGate(dir, nil)
	}
	var files []string
	for _, t := range targets {
		base := filepath.Base(t)
		switch {
		case filepath.Ext(t) == "":
			files = append(files, t)
		case !strings.HasSuffix(t, ".py"):
			return pythonFullGate(dir)
		case strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py"):
			files = append(files, t)
		default:
			importers := importingPyTests(dir, t)
			if len(importers) == 0 {
				return pythonFullGate(dir)
			}
			files = append(files, importers...)
		}
	}
	sort.Strings(files)
	return pythonScopeGate(dir, slices.Compact(files))
}

func pythonFullGate(dir string) string {
	return noteFull("a source file has no importing test", pythonScopeGate(dir, nil))
}

// noteFull prefixes gate with a one-line stderr note that the full test command runs instead of a narrowed one.
func noteFull(why, gate string) string {
	return "echo " + textutil.ShellQuote("verify: "+why+"; running the full test command") + " >&2 && " + gate
}

// skipPyDir reports dirs importingPyTests must not enter: hidden, virtualenv, vendored.
func skipPyDir(name string) bool {
	return strings.HasPrefix(name, ".") || name == "venv" || name == "node_modules" || name == "vendor"
}

func importingPyTests(dir, source string) (files []string) {
	mod := strings.TrimPrefix(strings.TrimSuffix(strings.ReplaceAll(source, "/", "."), ".py"), "src.")
	leaf := strings.TrimSuffix(filepath.Base(source), ".py")
	_ = filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if e.IsDir() {
			if p != dir && skipPyDir(e.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".py") {
			return nil
		}
		b := filepath.Base(p)
		if !strings.HasPrefix(b, "test_") && !strings.HasSuffix(b, "_test.py") {
			return nil
		}
		data, readErr := os.ReadFile(p)
		if readErr != nil {
			return nil
		}
		if pySourceImported(string(data), mod, leaf) {
			r, _ := filepath.Rel(dir, p)
			files = append(files, filepath.ToSlash(r))
		}
		return nil
	})
	return files
}

func pySourceImported(test, module, leaf string) bool {
	parent := strings.TrimSuffix(module, "."+leaf)
	return pythonImports(test, module) || pythonImports(test, leaf) || strings.Contains(test, "from "+parent+" import "+leaf) ||
		strings.Contains(test, "from ."+leaf+" import") || strings.Contains(test, "from . import "+leaf)
}

func pythonImports(test, module string) bool {
	return strings.Contains(test, "import "+module) || strings.Contains(test, "from "+module+" import")
}

// npmTargetGate runs test files directly and sources by related tests (none related passes); dirs use npm test.
func npmTargetGate(dir string, files []string) string {
	if len(files) == 0 {
		return npmScopeGate(nil)
	}
	targets, _ := splitDocs(files)
	if len(targets) == 0 {
		return ""
	}
	first, second := npmRunners(dir)
	if first == "" {
		return npmScopeGate(targets)
	}
	direct, related, dirs := npmKinds(targets)
	var steps []string
	if len(direct) > 0 {
		steps = append(steps, first+shellQuoteAll(direct))
	}
	if len(related) > 0 {
		steps = append(steps, second+shellQuoteAll(related))
	}
	if len(dirs) > 0 {
		steps = append(steps, npmScopeGate(dirs))
	}
	return strings.Join(steps, " && ")
}

func npmKinds(targets []string) (direct, related, dirs []string) {
	for _, f := range targets {
		switch {
		case filepath.Ext(f) == "":
			dirs = append(dirs, f)
		case strings.Contains(f, ".test.") || strings.Contains(f, ".spec.") || strings.Contains(f, "__tests__/"):
			direct = append(direct, f)
		default:
			related = append(related, f)
		}
	}
	return direct, related, dirs
}

// npmRunners names the vitest or jest runner the package declares (dependencies or test script), via npx --no-install.
func npmRunners(dir string) (first, second string) {
	data, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return "", ""
	}
	var pkg struct {
		Scripts         map[string]string `json:"scripts"`
		Dependencies    map[string]string `json:"dependencies"`
		DevDependencies map[string]string `json:"devDependencies"`
	}
	if json.Unmarshal(data, &pkg) != nil {
		return "", ""
	}
	uses := func(name string) bool {
		_, dep := pkg.Dependencies[name]
		_, dev := pkg.DevDependencies[name]
		return dep || dev || strings.Contains(pkg.Scripts["test"], name)
	}
	switch {
	case uses("vitest"):
		return "npx --no-install vitest run ", "npx --no-install vitest related --run --passWithNoTests "
	case uses("jest"):
		return "npx --no-install jest --runInBand --runTestsByPath ", "npx --no-install jest --runInBand --passWithNoTests --findRelatedTests "
	default:
		return "", ""
	}
}

// nearestManifest walks from a scoped file toward root, for nested crates and projects.
func nearestManifest(dir, target, suffix string) string {
	p := filepath.Join(dir, target)
	if !paths.FileExists(p) || !strings.HasSuffix(p, suffix) {
		p = filepath.Dir(p)
	}
	for {
		if paths.FileExists(filepath.Join(p, suffix)) {
			return filepath.Join(p, suffix)
		}
		if p == dir || p == filepath.Dir(p) {
			break
		}
		p = filepath.Dir(p)
	}
	return filepath.Join(dir, suffix)
}

var (
	cargoSectionRE = regexp.MustCompile(`(?m)^\s*\[([^\]]+)\]\s*$`)
	cargoNameRE    = regexp.MustCompile(`^\s*name\s*=\s*["']([^"']+)["']`)
)

// cargoPackageName reads name from the [package] section only.
func cargoPackageName(manifest []byte) string {
	in := false
	for line := range strings.SplitSeq(string(manifest), "\n") {
		if m := cargoSectionRE.FindStringSubmatch(line); m != nil {
			in = strings.TrimSpace(m[1]) == "package"
			continue
		}
		if m := cargoNameRE.FindStringSubmatch(line); in && m != nil {
			return m[1]
		}
	}
	return ""
}

// cargoTargetGate tests each touched crate whole (-p <crate>); a target with no named crate runs the full gate.
func cargoTargetGate(dir string, targets []string) string {
	const full = "cargo build && cargo test"
	var steps []string
	for _, t := range targets {
		data, err := os.ReadFile(nearestManifest(dir, t, "Cargo.toml"))
		name := ""
		if err == nil {
			name = cargoPackageName(data)
		}
		if name == "" {
			return noteFull("a target is in no named crate", full)
		}
		if step := "cargo test -p " + textutil.ShellQuote(name); !slices.Contains(steps, step) {
			steps = append(steps, step)
		}
	}
	if len(steps) == 0 {
		return full
	}
	return strings.Join(steps, " && ")
}

// fixedFullGate: no known-correct narrowed form (an empty filter fails or passes green), so run the full command.
func fixedFullGate(label, cmd string) func(string, []string) string {
	return func(string, []string) string { return noteFull(label+" has no narrowed form", cmd) }
}

func gradleTargetGate(dir string, _ []string) string {
	tool := "gradle"
	if paths.FileExists(filepath.Join(dir, "gradlew")) {
		tool = "./gradlew"
	}
	return noteFull("gradle has no narrowed form", tool+" test")
}

// ctestTargetGate runs from build/ when only that holds CTestTestfile.cmake; --no-tests=error fails an empty run.
func ctestTargetGate(dir string, _ []string) string {
	cmd := "ctest --no-tests=error"
	if !paths.FileExists(filepath.Join(dir, "CTestTestfile.cmake")) && paths.FileExists(filepath.Join(dir, "build", "CTestTestfile.cmake")) {
		cmd = "ctest --test-dir build --no-tests=error"
	}
	return noteFull("ctest has no narrowed form", cmd)
}
