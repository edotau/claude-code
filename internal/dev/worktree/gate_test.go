package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/hosttest"
)

// gateRepo is a git repo holding module example.com/m, with run and write helpers.
func gateRepo(t *testing.T) (dir string, run func(...string) string, write func(rel, body string)) {
	t.Helper()
	dir = gitRepo(t)
	run = func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write = func(rel, body string) { hosttest.WriteRel(t, dir, rel, body) }
	write("go.mod", "module example.com/m\n\ngo 1.22\n")
	return dir, run, write
}

// TestScopedVerifyGate covers scope rendering per toolchain and that a Makefile test target is never the gate.
func TestScopedVerifyGate(t *testing.T) {
	const goBase = fullGoGate
	const lintVerbBase = "claude-code agents diff --check --gates lint"
	const lintAll = lintVerbBase + " --all"
	cases := []struct {
		name, files string
		scope       []string
		lint        bool
		gate, src   string
	}{
		{"go empty scope", "go.mod", nil, false, goBase, "go.mod"},
		{"go root scope", "go.mod", []string{"./"}, false, goBase, "go.mod"},
		{"go dot scope", "go.mod", []string{"."}, false, goBase, "go.mod"},
		{"go one dir", "go.mod", []string{"./internal/x/"}, false,
			"go build ./... && go vet './internal/x/...' && go test './internal/x/...'", "go.mod"},
		{"go multi dir", "go.mod", []string{"a", "./b"}, false,
			"go build ./... && go vet './a/...' './b/...' && go test './a/...' './b/...'", "go.mod"},
		{"no toolchain", "", nil, false, "", "none"},
		{"makefile test only is not a gate", "Makefile", nil, false, "", "none"},
		{"go wins over makefile test", "go.mod,Makefile", nil, false, goBase, "go.mod"},
		{"lint-check prefixes the verb", "go.mod,Makefile:lint", nil, true, lintAll + " && " + goBase, "go.mod"},
		{"lint-check scopes the verb", "go.mod,Makefile:lint", []string{"./a/", "b c"}, true,
			lintVerbBase + ` --base "${HARNESS_LAND_BASE:-HEAD}" --path a --path 'b c'` + " && go build ./... && go vet './a/...' './b c/...' && go test './a/...' './b c/...'", "go.mod"},
		{"lint-only without toolchain", "Makefile:lint", nil, true, "", "none"},
		{"lint-check with makefile test only", "go.mod,Makefile", nil, true, goBase, "go.mod"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			writeGateFiles(t, dir, c.files)
			gate, src := ScopedVerifyGate(dir, c.scope, c.lint)
			if gate != c.gate || src != c.src {
				t.Errorf("gate=%q source=%q, want %q %q", gate, src, c.gate, c.src)
			}
		})
	}
}

// writeGateFiles writes toolchain markers, a CHECK-aware lint recipe, or a test-only Makefile.
func writeGateFiles(t *testing.T, dir, spec string) {
	t.Helper()
	for entry := range strings.SplitSeq(spec, ",") {
		if entry == "" {
			continue
		}
		body := "module m\n"
		if entry == "Makefile" {
			body = "test:\n\ttrue\n"
		}
		if entry == "Makefile:lint" {
			entry, body = "Makefile", "lint:\n\tgo run ./cmd/lint --check=$(CHECK)\n"
		}
		if err := os.WriteFile(filepath.Join(dir, entry), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestScopedVerifyGateQuotesScope(t *testing.T) {
	scope := []string{"tests/my pkg", "dir[1]", "x; echo injected", "$(printf substituted)"}
	goTargets := " <./tests/my pkg/...> <./dir[1]/...> <./x; echo injected/...> <./$(printf substituted)/...>\n"
	pyTargets := " <tests/my pkg> <dir[1]> <x; echo injected> <$(printf substituted)>\n"
	stub := "go() { printf go; printf ' <%s>' \"$@\"; printf '\\n'; }; " +
		"pytest() { printf pytest; printf ' <%s>' \"$@\"; printf '\\n'; }; " +
		"ruff() { printf ruff; printf ' <%s>' \"$@\"; printf '\\n'; }; "
	for _, c := range []struct {
		name, files, want string
		scope             []string
	}{
		{"go", "go.mod", "go <build> <./...>\ngo <vet>" + goTargets + "go <test>" + goTargets, scope},
		{"python", "pyproject.toml,ruff.toml", "ruff <check>" + pyTargets + "pytest" + pyTargets, scope},
		{"go apostrophe", "go.mod", "go <build> <./...>\ngo <vet> <./quote's/...>\ngo <test> <./quote's/...>\n", []string{"quote's"}},
		{"python apostrophe", "pyproject.toml,ruff.toml", "ruff <check> <quote's>\npytest <quote's>\n", []string{"quote's"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			writeGateFiles(t, dir, c.files)
			if err := os.MkdirAll(filepath.Join(dir, "dir1", "..."), 0o755); err != nil {
				t.Fatal(err)
			}
			gate, _ := ScopedVerifyGate(dir, c.scope, false)
			var out, stderr strings.Builder
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := runVerify(ctx, dir, stub+gate, "", &out, &stderr); err != nil {
				t.Fatalf("runVerify: %v; stderr=%s", err, &stderr)
			}
			if got := out.String(); got != c.want {
				t.Fatalf("scope arguments changed during shell execution:\ngot  %q\nwant %q", got, c.want)
			}
		})
	}
}

func TestScopedVerifyGateRuffTable(t *testing.T) {
	for _, c := range []struct {
		name, toml string
		wantRuff   bool
	}{
		{"no table", "[project]\nname = 'example'\n", false},
		{"comment", "# [tool.ruff]\n", false},
		{"other table", "[tool.ruffle]\n", false},
		{"string value", "description = '[tool.ruff]'\n", false},
		{"ruff table", "[tool.ruff]\n", true},
		{"ruff subtable", "[tool.ruff.lint]\n", true},
		{"indented table", "  [tool.ruff] # lint configuration\n", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte(c.toml), 0o644); err != nil {
				t.Fatal(err)
			}
			want := "(pytest)"
			if c.wantRuff {
				want = "ruff check . && " + want
			}
			if gate, source := ScopedVerifyGate(dir, nil, false); gate != want || source != "pyproject" {
				t.Fatalf("gate=%q source=%q, want %q from pyproject", gate, source, want)
			}
		})
	}
}

// Cancelling must kill the gate's grandchildren, so a non-file writer's pipe closes and Wait returns.
func TestRunVerifyCancelKillsProcessTree(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	origWait, origGrace := gateWaitDelay, gateCancelGrace
	gateWaitDelay, gateCancelGrace = time.Hour, 20*time.Millisecond // only killing the group can release the pipe before this
	t.Cleanup(func() { gateWaitDelay, gateCancelGrace = origWait, origGrace })
	var out strings.Builder
	_ = runVerify(ctx, t.TempDir(), "sleep 600 & wait", "", &out, &out)
}

// The vault master key must not reach the gate process.
func TestRunVerifyDropsVaultKey(t *testing.T) {
	t.Setenv("HARNESS_VAULT_KEY", "sekrit")
	var out strings.Builder
	if err := runVerify(context.Background(), t.TempDir(), `echo "key=[${HARNESS_VAULT_KEY}]"`, "", &out, &out); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out.String()); got != "key=[]" {
		t.Errorf("gate saw %q, want the vault key stripped", got)
	}
}

// A failing step cancels its siblings, and every step's output still reaches the writers.
func TestRunStepsFirstFailureCancelsRest(t *testing.T) {
	origGrace := gateCancelGrace
	gateCancelGrace = 20 * time.Millisecond
	t.Cleanup(func() { gateCancelGrace = origGrace })
	var out, errOut bytes.Buffer
	start := time.Now()
	_, err := runTimed(context.Background(), gateAt{Dir: t.TempDir()}, []string{"sleep 30", "echo hi; exit 3"}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "exit 3") {
		t.Fatalf("err = %v, want the failing step's exit 3", err)
	}
	if time.Since(start) > 10*time.Second || !strings.Contains(out.String(), "hi") {
		t.Fatalf("slept %v, out=%q; want the sibling cancelled and output kept", time.Since(start), out.String())
	}
}

func TestParseGateFailures(t *testing.T) {
	got := parseGateFailures("# m\n./a.go:2:5: undefined: x\n--- FAIL: TestY (0.00s)\nFAIL\n")
	if len(got) != 1 || got[0].DiagnosticID == "" {
		t.Fatalf("located failure: got %+v", got)
	}
	if got[0].DiagnosticID = ""; got[0] != (gateFailure{File: "a.go", Line: 2, Text: "undefined: x"}) {
		t.Fatalf("located failure: got %+v", got)
	}
	if got = parseGateFailures("my dir/a b.go:7: bad\n"); len(got) != 1 || got[0].File != "my dir/a b.go" || got[0].Line != 7 {
		t.Fatalf("path with spaces: got %+v", got)
	}
	got = parseGateFailures("ok\n--- FAIL: TestY (0.00s)\nFAIL\n")
	if len(got) != 1 || got[0].File != "" || got[0].Text != "--- FAIL: TestY (0.00s)" {
		t.Fatalf("unlocated failure keeps the first FAIL line: got %+v", got)
	}
}

func TestGateDiagnosticIDs(t *testing.T) {
	ids := func(out string) []string {
		var r []string
		for _, f := range parseGateFailures(out) {
			r = append(r, f.DiagnosticID)
		}
		return r
	}
	base := ids("a.go:1: bad (0.2s)\na.go:9: bad (3ms)\nb.go:1: bad\na.go:1: other\n")
	if !slices.Equal(base, ids("a.go:1: bad (0.2s)\na.go:9: bad (3ms)\nb.go:1: bad\na.go:1: other\n")) {
		t.Fatalf("ids not stable across identical input: %v", base)
	}
	if len(slices.Compact(slices.Sorted(slices.Values(base)))) != len(base) {
		t.Fatalf("ids shared within a run: %v", base)
	}
	if got := ids("a.go:40: bad (9s)\n"); got[0] != ids("a.go:7: bad (1ms)\n")[0] {
		t.Fatalf("id moved with line or timing: %v", got)
	}
	if ids("a.go:1: see /tmp/x1/a.go:40:3\n")[0] != ids("a.go:1: see /tmp/x2/a.go:50:9\n")[0] {
		t.Fatal("id moved with a temp path line")
	}
	if ids("a.go:1: bad\n")[0] == ids("b.go:1: bad\n")[0] || ids("a.go:1: bad\n")[0] == ids("a.go:1: worse\n")[0] {
		t.Fatal("distinct failures share an id")
	}
}

func TestRunScopedGateCarriesIDs(t *testing.T) {
	binDir := t.TempDir()
	stub := "#!/bin/sh\nprintf '# example.com/m\\n./a.go:3:16: undefined: x\\n' >&2\nexit 2\n"
	if err := os.WriteFile(filepath.Join(binDir, "go"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir, _, write := gateRepo(t)
	write("a.go", "package m\n\nfunc F() int { return x }\n")
	r, err := RunScopedGate(context.Background(), dir, nil, false)
	if err != nil || len(r.ChangeIDs) != len(r.Changed) || len(r.Changed) == 0 || r.ChangeIDs[0] != shortID(r.Changed[0]) {
		t.Fatalf("change ids %v do not align with changed %v (err %v)", r.ChangeIDs, r.Changed, err)
	}
	requireRedGateObserved(t, r)
}

// requireRedGateObserved wants a.go in the changed set, a nonzero exit and the a.go:3 failure with a diagnostic id.
func requireRedGateObserved(t *testing.T, r GateRun) {
	t.Helper()
	if !slices.ContainsFunc(r.Changed, func(s string) bool { return strings.HasPrefix(s, "a.go ") }) {
		t.Fatalf("changed: %v, want a.go with its hash", r.Changed)
	}
	if r.Exit == nil || *r.Exit == 0 {
		t.Fatalf("exit = %v, want a nonzero observed exit", r.Exit)
	}
	if len(r.Failures) == 0 || r.Failures[0].DiagnosticID == "" || r.Failures[0].File != "a.go" || r.Failures[0].Line != 3 {
		t.Fatalf("failures %+v, want a.go:3 with a diagnostic id", r.Failures)
	}
}

func nul(files ...string) string { return strings.Join(files, "\x00") + "\x00" }

// pytest exit 5 fails a lane with a .py or pytest-config change, else passes with a note; runGit is scripted.
func TestEmptyPytestNeedsPyChange(t *testing.T) {
	exitCode := func(n int) error { return exec.Command("bash", "-c", fmt.Sprintf("exit %d", n)).Run() }
	tests := []struct {
		name, diff, base, verdict string
		diffErr, pytest           error
		diffs                     int // git diff calls expected
	}{
		{"docs only passes with a note", nul("notes.md"), "b0", "pass", nil, exitCode(5), 1},
		{"py change fails", nul("notes.md", "tests/test_x.py"), "b0", "no tests", nil, exitCode(5), 1},
		{"pytest config change fails", nul("sub/pytest.ini"), "b0", "no tests", nil, exitCode(5), 1},
		{"unreadable diff fails", "", "b0", "no tests", errors.New("diff failed"), exitCode(5), 1},
		{"no base fails without a diff", "", "", "no tests", nil, exitCode(5), 0},
		{"other exit stays unchanged", nul("tests/test_x.py"), "b0", "other", nil, exitCode(1), 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			calls := scriptGit(t, tc.diff, tc.diffErr)
			var out bytes.Buffer
			err := emptyPytest(context.Background(), "/repo", tc.base, tc.pytest, &out)
			verdict := "other"
			switch {
			case errors.Is(err, errNoTests):
				verdict = "no tests"
			case err == nil:
				verdict = "pass"
			}
			if verdict != tc.verdict || (verdict == "pass") != strings.Contains(out.String(), "no tests collected") {
				t.Fatalf("verdict=%s err=%v out=%q, want %s", verdict, err, out.String(), tc.verdict)
			}
			if len(*calls) != tc.diffs || tc.diffs == 1 && !slices.Contains((*calls)[0], tc.base+"...HEAD") {
				t.Fatalf("git calls = %v, want %d diff against %s...HEAD", *calls, tc.diffs, tc.base)
			}
		})
	}
}

func TestScopedVerifyGatePythonOptionLikePath(t *testing.T) {
	for _, c := range []struct {
		name, files, want string
	}{
		{"pytest", "pyproject.toml", "(pytest './--collect-only')"},
		{"ruff and pytest", "pyproject.toml,ruff.toml", "ruff check './--collect-only' && (pytest './--collect-only')"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			writeGateFiles(t, dir, c.files)
			gate, source := ScopedVerifyGate(dir, []string{"./--collect-only"}, false)
			if gate != c.want || source != "pyproject" {
				t.Fatalf("option-like scope must stay a path: gate=%q source=%q, want %q from pyproject", gate, source, c.want)
			}
		})
	}
}

func scopeFixture(t *testing.T, goMod bool) string {
	t.Helper()
	dir := t.TempDir()
	if goMod {
		hosttest.WriteRel(t, dir, "go.mod", "module x\n")
	}
	for rel, body := range map[string]string{
		"a/a.go": "package a\n", "a/testdata/x.txt": "x", "a/testdata/fx.md": "# fx",
		"a/inner/n.txt": "n", "docs/readme.md": "# r", "b/b.go": "package b\n",
	} {
		hosttest.WriteRel(t, dir, rel, body)
	}
	return dir
}

func TestScopeTargets(t *testing.T) {
	cases := []struct {
		name       string
		goMod      bool
		scope      []string
		scoped     bool
		code, docs []string
	}{
		{"none", true, nil, false, nil, nil},
		{"module root", true, []string{"."}, false, nil, nil},
		{"docs only", true, []string{"docs/readme.md"}, true, nil, []string{"docs/readme.md"}},
		{"deleted go file", true, []string{"a/gone.go"}, true, []string{"a/gone.go"}, nil},
		{"deleted go file without go.mod", false, []string{"a/gone.go"}, true, []string{"a"}, nil},
		{"deleted file in gone dir", true, []string{"gone/x.txt"}, true, []string{"."}, nil},
		{"testdata md is code", true, []string{"a/testdata/fx.md"}, true, []string{"a/testdata/fx.md"}, nil},
		{"testdata file", true, []string{"a/testdata/x.txt"}, true, []string{"a/testdata/x.txt"}, nil},
		{"mixed", true, []string{"a/a.go", "docs/readme.md"}, true, []string{"a/a.go"}, []string{"docs/readme.md"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scoped, code, docs := scopeTargets(scopeFixture(t, tc.goMod), tc.scope)
			if scoped != tc.scoped || !slices.Equal(code, tc.code) || !slices.Equal(docs, tc.docs) {
				t.Fatalf("got %v %v %v, want %v %v %v", scoped, code, docs, tc.scoped, tc.code, tc.docs)
			}
		})
	}
}

func TestValidGoScope(t *testing.T) {
	cases := []struct {
		name          string
		goMod         bool
		in, out, drop []string
	}{
		{"no go.mod passes through", false, []string{"docs", "x"}, []string{"docs", "x"}, nil},
		{"go file stays", true, []string{"a/a.go"}, []string{"a/a.go"}, nil},
		{"deleted go file in live dir", true, []string{"a/gone.go"}, []string{"a/gone.go"}, nil},
		{"deleted go file in gone dir climbs to root", true, []string{"gone/x.go"}, []string{"."}, nil},
		{"testdata maps to its package", true, []string{"a/testdata/x.txt"}, []string{"a"}, nil},
		{"no-go dir climbs", true, []string{"a/inner"}, []string{"a"}, nil},
		{"climb duplicates collapse", true, []string{"a/inner/n.txt", "a/inner"}, []string{"a"}, nil},
		{"docs-only dir is dropped, never the root", true, []string{"docs", "b/b.go"}, []string{"b/b.go"}, []string{"docs"}},
		{"go.mod is the module", true, []string{"go.mod"}, []string{"."}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, drop := validGoScope(scopeFixture(t, tc.goMod), tc.in)
			if !slices.Equal(out, tc.out) || !slices.Equal(drop, tc.drop) {
				t.Fatalf("got %v dropped %v, want %v dropped %v", out, drop, tc.out, tc.drop)
			}
		})
	}
}
