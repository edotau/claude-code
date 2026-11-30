package quality

import (
	"debug/buildinfo"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/dev/worktree/worktreetest"
	"github.com/edotau/claude-code/internal/memory"
	"github.com/edotau/claude-code/internal/memory/memtest"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// TestMain isolates the host (HOME, config dir, PATH tools); node is handed to useNode via PLANLINT_NODE first.
func TestMain(m *testing.M) {
	if node, err := exec.LookPath("node"); err == nil && os.Getenv("PLANLINT_NODE") == "" {
		_ = os.Setenv("PLANLINT_NODE", node)
	}
	cleanup := hosttest.Setup()
	scan := worktree.ProcessScan
	worktreetest.StubProcessScanForTest(scan.In, scan.Up, scan.Procs, scan.Agents)
	tb := &hosttest.MainTB{}
	memtest.StubSpawn(tb, true)
	worktree.PeerScan = func(string, []string) ([]worktree.Proc, error) { return nil, nil }
	code := m.Run()
	for _, f := range tb.Cleanups {
		f()
	}
	hosttest.Cleanup()
	cleanup()
	os.Exit(code)
}

func TestGofmtRuntimeCache(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	tool := filepath.Join(t.TempDir(), "gofmt")
	if err := os.WriteFile(tool, []byte("fake gofmt"), 0o600); err != nil {
		t.Fatal(err)
	}
	original := readGofmtBuildInfo
	t.Cleanup(func() { readGofmtBuildInfo = original })
	calls, version := 0, runtime.Version()
	readGofmtBuildInfo = func(path string) (*buildinfo.BuildInfo, error) {
		if path != paths.Real(tool) {
			t.Fatalf("buildinfo path = %q, want %q", path, paths.Real(tool))
		}
		calls++
		return &buildinfo.BuildInfo{GoVersion: version}, nil
	}
	check := func(want bool, reads int) {
		t.Helper()
		if got := cachedGofmtMatchesRuntime(tool); got != want || calls != reads {
			t.Fatalf("match = %v, reads = %d; want %v, %d", got, calls, want, reads)
		}
	}
	check(true, 1)
	check(true, 1)
	version = "different Go version"
	changed := time.Now().Add(time.Hour)
	if err := os.Chtimes(tool, changed, changed); err != nil {
		t.Fatal(err)
	}
	check(false, 2)
	check(false, 2)
	cache := filepath.Join(paths.StateDir(), "gofmt-runtime")
	if err := os.WriteFile(cache, []byte("malformed"), 0o600); err != nil {
		t.Fatal(err)
	}
	check(false, 3)
	check(false, 3)
}

func TestMakeRecipeAndTargetLine(t *testing.T) {
	body := "FMT := gofmt\nformat := no\n\n.PHONY: format\nformat: deps ## help\n\t@echo one\n\n# a comment does not end the recipe\n\t$(FMT) -w $(FILE)\nX := 1\n\tnot a recipe line\nfmt:\n\tgo fmt ./...\n"
	if got := makeRecipe(body, "format"); got != "@echo one\n$(FMT) -w $(FILE)" {
		t.Errorf("format recipe = %q", got)
	}
	if got := makeRecipe(body, "fmt"); got != "go fmt ./..." {
		t.Errorf("fmt recipe = %q", got)
	}
	if makeRecipe(body, "lint") != "" {
		t.Error("an absent target must yield no recipe")
	}
	if isTargetLine("format := x", "format") || isTargetLine("formatter: x", "format") || !isTargetLine("format : deps", "format") {
		t.Error("isTargetLine")
	}
	if !recipeReads("x ${TARGET}", "TARGET") || recipeReads("x $(TARGETS)", "TARGET") {
		t.Error("recipeReads")
	}
}

func makeRepo(t *testing.T, makefile string) (root, mine, other string) {
	t.Helper()
	for _, tool := range []string{"make", "gofmt"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not on PATH", tool)
		}
	}
	root, _ = filepath.EvalSymlinks(t.TempDir())
	ugly := "package x\nfunc  F( ) {}\n"
	mine, other = filepath.Join(root, "mine.go"), filepath.Join(root, "other.go")
	for _, f := range []string{mine, other} {
		if err := os.WriteFile(f, []byte(ugly), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "Makefile"), []byte(makefile), 0o644); err != nil {
		t.Fatal(err)
	}
	return root, mine, other
}

func formatted(t *testing.T, path string) bool {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return !strings.Contains(string(b), "func  F")
}

// A per-file format target is the project's own formatter: it runs on the one file and nothing else.
func TestMakeFormatUsesRepoTarget(t *testing.T) {
	_, mine, other := makeRepo(t, ".PHONY: format\nformat:\n\tgofmt -w $(FILE)\n")
	if !formatOK(mine) {
		t.Fatal("formatFile must report the make target ran")
	}
	if !formatted(t, mine) || formatted(t, other) {
		t.Error("the target must format exactly the named file")
	}
}

// A whole-tree target reads no per-file variable: skipped, and the extension chain formats instead.
func TestMakeFormatSkipsWholeTreeTarget(t *testing.T) {
	root, mine, other := makeRepo(t, "format:\n\tgofmt -w .\n\ttouch ran-make\n")
	if makeFormat(mine) {
		t.Fatal("a target without a per-file variable must not run")
	}
	if _, err := os.Stat(filepath.Join(root, "ran-make")); err == nil {
		t.Error("the whole-tree target ran")
	}
	if !formatOK(mine) || !formatted(t, mine) || formatted(t, other) {
		t.Error("the extension chain must still format the one file")
	}
}

func TestMakeFormatRejectsMixedWholeTreeRecipe(t *testing.T) {
	_, mine, other := makeRepo(t, "format:\n\techo $(FILE)\n\tgofmt -w .\n")
	if !formatOK(mine) {
		t.Fatal("the per-file fallback must succeed")
	}
	if !formatted(t, mine) {
		t.Error("the session-written file was not formatted")
	}
	if formatted(t, other) {
		t.Error("a recipe that only names the file in echo rewrote an unrelated file")
	}
}

// A recipe that provisions an environment, or whose dry run never names the file, is never run for real.
func TestMakeFormatRefusesProvisioningAndUnreachedVariable(t *testing.T) {
	root, mine, _ := makeRepo(t, "format:\n\tpip install black && gofmt -w $(FILE)\n\ttouch ran-make\n")
	if makeFormat(mine) {
		t.Error("a provisioning recipe must not run")
	}
	if _, err := os.Stat(filepath.Join(root, "ran-make")); err == nil {
		t.Error("the provisioning target ran")
	}
	root, mine, _ = makeRepo(t, "format:\n\t$(if $(FILE),touch ran-make,)\n")
	if makeFormat(mine) {
		t.Error("a recipe that reads the variable but whose plan never names the file must not run")
	}
	if _, err := os.Stat(filepath.Join(root, "ran-make")); err == nil {
		t.Error("the unreached-variable target ran")
	}
}

// formatPythonFixture builds a project whose .venv/bin tools append their argv to a trace file.
func formatPythonFixture(t *testing.T) (root, py, trace string) {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	t.Helper()
	root = t.TempDir()
	bin := filepath.Join(root, ".venv", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	trace = filepath.Join(root, "trace")
	for _, tool := range []string{"ruff", "autoflake", "isort", "black"} {
		script := "#!/bin/sh\necho " + tool + " \"$@\" >> " + trace + "\n"
		if err := os.WriteFile(filepath.Join(bin, tool), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	py = filepath.Join(root, "pkg", "m.py")
	if err := os.MkdirAll(filepath.Dir(py), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(py, []byte("x=1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "pyproject.toml"), []byte("[tool.black]\nline-length = 100\n[tool.autoflake]\nremove-all-unused-imports = true\n[tool.ruff.lint]\nselect = [\"E\"]\n"), 0o644)
	return root, py, trace
}

func TestFormatPythonPartialFailureRemainsRetryable(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	root, py, trace := formatPythonFixture(t)
	if err := os.WriteFile(filepath.Join(root, "pyproject.toml"), []byte("[tool.isort]\n[tool.black]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	black := filepath.Join(root, ".venv", "bin", "black")
	script := "#!/bin/sh\necho black >> " + trace + "\n"
	if err := os.WriteFile(black, []byte(script+"exit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	stamps, _ := formatAll([]string{py})
	if len(stamps) != 0 {
		t.Fatal("isort success followed by black failure must not stamp the file")
	}
	got, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	if want := "isort --quiet " + py + "\nblack\n"; string(got) != want {
		t.Fatalf("formatter chain = %q, want %q", got, want)
	}
	if err := os.WriteFile(black, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	eligible, _ := selectForFormat(root, []string{filepath.Join("pkg", "m.py")}, stamps, map[string]bool{paths.Real(py): true})
	if retried, _ := formatAll(eligible); len(retried) != 1 {
		t.Fatal("the unchanged file must be retried and stamped once black succeeds")
	}
}

// The declared python chain runs each declared tool from the project venv in order; an undeclared project uses ruff.
func TestFormatPythonDeclaredChain(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not on PATH")
	}
	root, py, trace := formatPythonFixture(t)

	if !pythonOK(py) {
		t.Fatal("the declared chain must report it ran")
	}
	got, _ := os.ReadFile(trace)
	lines := strings.Split(strings.TrimSpace(string(got)), "\n")
	want := []string{"ruff check --fix --quiet " + py, "autoflake --in-place --quiet " + py, "black --quiet " + py}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Errorf("chain ran %q, want %q", lines, want)
	}

	// No classic tool declared → the ruff chain, from the project dir.
	_ = os.Remove(trace)
	_ = os.WriteFile(filepath.Join(root, "pyproject.toml"), []byte("[project]\nname = \"x\"\n"), 0o644)
	if !pythonOK(py) {
		t.Fatal("the ruff chain must report it ran")
	}
	got, _ = os.ReadFile(trace)
	if s := string(got); !strings.Contains(s, "ruff check --fix") || !strings.Contains(s, "ruff format --quiet") || strings.Contains(s, "black") {
		t.Errorf("ruff chain ran %q", s)
	}
}

func TestMakeFormatRejectsFileAndWholeTreeArguments(t *testing.T) {
	_, mine, other := makeRepo(t, "format:\n\tgofmt -w $(FILE) .\n")
	if makeFormat(mine) {
		t.Fatal("a command naming both the target file and the whole tree must not run")
	}
	if formatted(t, mine) || formatted(t, other) {
		t.Fatal("rejecting the whole-tree command must leave both files untouched")
	}
	if !formatOK(mine) || !formatted(t, mine) || formatted(t, other) {
		t.Fatal("the fallback must format only the target file")
	}
}

func formatOK(path string) bool { ok, _ := formatFile(path); return ok }

func pythonOK(path string) bool { ok, _ := formatPython(path); return ok }

// A formatter missing from PATH is counted per tool, and noted once per session.
func TestMissingFormatterNotedOncePerSession(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	dir := t.TempDir()
	var files []string
	for _, name := range []string{"a.sh", "b.sh", "c.bash", "d.txt"} {
		f := filepath.Join(dir, name)
		if err := os.WriteFile(f, []byte("echo  hi\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	stamps, missing := formatAll(files)
	if len(stamps) != 0 || len(missing) != 2 || missing[skipKey{"shfmt", ".sh"}] != 2 {
		t.Fatalf("formatAll = %v, missing %v; want shfmt counted per extension, .txt not at all", stamps, missing)
	}
	want := "format-stop: shfmt not found; 1 .bash file(s), 2 .sh file(s) left unformatted"
	if got := missingNotes("s1", missing); got != want {
		t.Fatalf("first note = %q, want %q", got, want)
	}
	if got := missingNotes("s1", missing); got != "" {
		t.Errorf("second note in one session = %q, want none", got)
	}
	if got := missingNotes("s2", missing); got != want {
		t.Errorf("a new session must be told again, got %q", got)
	}
	if got := missingNotes("s3", nil); got != "" {
		t.Errorf("nothing skipped must print no note, got %q", got)
	}
}

func TestFormatGoInProcessFormatsAndSkipsBadSyntax(t *testing.T) {
	dir := t.TempDir()
	good, bad := filepath.Join(dir, "a.go"), filepath.Join(dir, "b.go")
	const broken = "package a\nfunc ( {\n"
	if err := os.WriteFile(good, []byte("package a\nfunc  F( ){}\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte(broken), 0o640); err != nil {
		t.Fatal(err)
	}
	if !formatGoInProcess(good) || formatGoInProcess(bad) {
		t.Fatal("good must format, bad must report failure")
	}
	if got, _ := os.ReadFile(good); string(got) != "package a\n\nfunc F() {}\n" {
		t.Fatalf("not formatted: %q", got)
	}
	if got, _ := os.ReadFile(bad); string(got) != broken {
		t.Fatalf("parse error must leave the file untouched: %q", got)
	}
}

// fakeMdsmith installs a mdsmith whose fix turns "+ " bullets into "- " under a config dir with .mdsmith.yml.
func fakeMdsmith(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake mdsmith is a /bin/sh script")
	}
	config := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	hosttest.WriteRel(t, config, ".mdsmith.yml", "rules: {}\n")
	hosttest.WriteExec(t, filepath.Join(config, "bin", "mdsmith"),
		"#!/bin/sh\n[ \"$1\" = fix ] || exit 0\nfor f; do :; done\n/usr/bin/sed 's/^+ /- /' \"$f\" > \"$f.tmp\" && /bin/mv \"$f.tmp\" \"$f\"\n")
	return config
}

func TestFormatFileMarkdown(t *testing.T) {
	config := fakeMdsmith(t)
	md := filepath.Join(config, "plans", "p.md")
	hosttest.WriteRel(t, config, "plans/p.md", "# T\n\n+ one\n")
	if ok, missing := formatFile(md); !ok || missing != "" {
		t.Fatalf("formatFile = %v, %q", ok, missing)
	}
	if got, _ := os.ReadFile(md); string(got) != "# T\n\n- one\n" {
		t.Fatalf("not fixed: %q", got)
	}
	rep := filepath.Join(config, "memory", "reports", "r.md")
	long := "# T\n\n" + strings.Repeat("word ", 40) + "\n"
	hosttest.WriteRel(t, config, "memory/reports/r.md", long)
	formatFile(rep)
	if got, _ := os.ReadFile(rep); string(got) != memory.FormatMarkdown(long) || string(got) == long {
		t.Fatalf("memory report not wrapped as memory fmt does: %q", got)
	}
	if err := os.Remove(filepath.Join(config, "bin", "mdsmith")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	if ok, missing := formatFile(md); ok || missing != "mdsmith" {
		t.Fatalf("absent mdsmith = %v, %q; want missing mdsmith", ok, missing)
	}
}
