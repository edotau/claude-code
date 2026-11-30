package inspect

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Guards C4: a pattern that is not ./path or ./path/... (or climbs out) exits 2 before any tool runs.
func TestLintPackagesRejectsBadPatterns(t *testing.T) {
	for _, pkg := range []string{"foo;rm", "../x", "./a/../b", "./x y", "/abs/path", "internal/x", "./x$(id)", "./x|y", ""} {
		var out, errBuf bytes.Buffer
		if got := LintPackages(PackageLintOptions{Dir: t.TempDir(), Pkgs: []string{pkg}, Out: &out, Err: &errBuf}); got != CheckExitUsage {
			t.Errorf("%q: exit %d, want %d", pkg, got, CheckExitUsage)
		}
		if pkg != "" && !strings.Contains(errBuf.String(), "invalid Go package pattern") {
			t.Errorf("%q: stderr %q lacks the pattern error", pkg, errBuf.String())
		}
	}
	var errBuf bytes.Buffer
	if got := LintPackages(PackageLintOptions{Dir: t.TempDir(), Err: &errBuf}); got != CheckExitUsage {
		t.Errorf("no packages: exit %d, want %d", got, CheckExitUsage)
	}
}

// Guards C4: ./path and ./path/... patterns pass the validation (checked on the pattern; golangci-lint is not run).
func TestLintPackagePatternAccepts(t *testing.T) {
	for _, pkg := range []string{".", "./...", "./internal/x", "./internal/x/...", "./cmd/claude-code", "./a_b/c-d.e/..."} {
		if !pkgPattern.MatchString(pkg) || strings.Contains(strings.TrimSuffix(strings.TrimSuffix(pkg, "..."), "/"), "..") {
			t.Errorf("%q: rejected, want accepted", pkg)
		}
	}
}

type lintCall struct {
	name string
	args []string
}

// stubLint swaps the gate seams: go list answers goErr, golangci-lint answers out and err; calls are recorded.
func stubLint(t *testing.T, goErr error, out string, err error) *[]lintCall {
	t.Helper()
	origRun, origLook := gateRun, gateLookPath
	t.Cleanup(func() { gateRun, gateLookPath = origRun, origLook })
	var calls []lintCall
	gateLookPath = func(name string) (string, error) { return name, nil }
	gateRun = func(_ context.Context, _ string, name string, args ...string) (string, error) {
		calls = append(calls, lintCall{name, slices.Clone(args)})
		if name == "go" {
			return "", goErr
		}
		return out, err
	}
	return &calls
}

// golangciDir is a project dir that ships its own golangci config, so the lint runs golangci-lint.
func golangciDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".golangci.yml"), []byte("version: \"2\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func runLint(t *testing.T, format string) (int, string, string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	code := LintPackages(PackageLintOptions{Dir: golangciDir(t), Base: "origin/main", Format: format,
		Pkgs: []string{"./internal/a", "./internal/b/..."}, Out: &out, Err: &errBuf})
	return code, out.String(), errBuf.String()
}

func TestLintPackagesPassesPackagesAndBaseToGolangci(t *testing.T) {
	calls := stubLint(t, nil, "", nil)
	if code, out, _ := runLint(t, ""); code != 0 {
		t.Fatalf("clean: exit %d, out %q; want 0", code, out)
	}
	if len(*calls) != 2 || (*calls)[0].name != "go" || !slices.Equal((*calls)[0].args, []string{"list", "./internal/a", "./internal/b/..."}) {
		t.Fatalf("calls = %v; want go list with both packages first", *calls)
	}
	lint := (*calls)[1]
	if !strings.HasSuffix(lint.name, "golangci-lint") || !slices.Contains(lint.args, "--new-from-rev=origin/main") ||
		!slices.Contains(lint.args, "./internal/a") || !slices.Contains(lint.args, "./internal/b/...") {
		t.Errorf("golangci call = %v; want --new-from-rev=origin/main and both packages", lint)
	}
}

func TestLintPackagesOutcomes(t *testing.T) {
	finding := "internal/a/x.go:3:1: unused variable (unused)\n"
	cases := []struct {
		name    string
		goErr   error
		out     string
		err     error
		want    int
		wantOut string
	}{
		{"findings", nil, finding, errors.New("exit status 1"), CheckExitFindings, "unused variable"},
		{"tool failure, no output", nil, "", errors.New("exit status 3"), CheckExitFindings, "golangci-lint: exit status 3"},
		{"go list failure", errors.New("exit status 1"), "", nil, CheckExitUsage, ""},
	}
	for _, c := range cases {
		stubLint(t, c.goErr, c.out, c.err)
		code, out, errOut := runLint(t, "")
		if code != c.want || !strings.Contains(out+errOut, c.wantOut) {
			t.Errorf("%s: exit %d, out %q, err %q; want exit %d containing %q", c.name, code, out, errOut, c.want, c.wantOut)
		}
	}
}

func TestLintPackagesJSONFormat(t *testing.T) {
	stubLint(t, nil, "internal/a/x.go:3:1: unused variable (unused)\n", errors.New("exit status 1"))
	code, out, _ := runLint(t, "json")
	var rep CheckReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, out)
	}
	if code != CheckExitFindings || len(rep.Findings) != 1 || len(rep.Checks) == 0 {
		t.Errorf("exit %d, report %+v; want exit 1 with one finding and check rows", code, rep)
	}
}

// Guards C4: the module-root patterns `.` and `./...` reach go list and golangci unchanged.
func TestLintPackagesModuleRootPatterns(t *testing.T) {
	calls := stubLint(t, nil, "", nil)
	var out, errBuf bytes.Buffer
	pkgs := []string{".", "./..."}
	if code := LintPackages(PackageLintOptions{Dir: golangciDir(t), Base: "main", Pkgs: pkgs, Out: &out, Err: &errBuf}); code != 0 {
		t.Fatalf("exit %d, err %q; want 0", code, errBuf.String())
	}
	if len(*calls) != 2 || !slices.Equal((*calls)[0].args, []string{"list", ".", "./..."}) ||
		!slices.Contains((*calls)[1].args, ".") || !slices.Contains((*calls)[1].args, "./...") {
		t.Fatalf("calls = %v; want both patterns passed through", *calls)
	}
}
