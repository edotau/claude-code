package source

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/hosttest"
)

const cleanGo = "package fx\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n"

// longGo is cleanGo plus a 2-line comment block and a function over the medium 50-line limit.
func longGo() string {
	var b strings.Builder
	b.WriteString(cleanGo)
	b.WriteString("\n// first prose line\n// second prose line\nfunc Long() int {\n\tx := 0\n")
	for i := range 60 {
		fmt.Fprintf(&b, "\tx += %d\n", i)
	}
	b.WriteString("\treturn x\n}\n")
	return b.String()
}

func gitFixture(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := hosttest.Repo(t)
	hosttest.WriteRel(t, dir, "fx.go", cleanGo)
	hosttest.WriteRel(t, dir, "notes.txt", "a\n")
	hosttest.In(t, dir, "add", ".")
	hosttest.In(t, dir, "commit", "-q", "-m", "init")
	t.Chdir(dir)
	return dir
}

func runSimplifyJSON(t *testing.T, args ...string) simplifyReport {
	t.Helper()
	var out, errb bytes.Buffer
	if code := RunSimplify(append(args, "--json"), &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	var r simplifyReport
	if err := json.Unmarshal(out.Bytes(), &r); err != nil {
		t.Fatalf("bad JSON: %v\n%s", err, out.String())
	}
	return r
}

func hasSmell(f simplifyFile, typ string) bool {
	for _, s := range f.Quality.Smells {
		if s.Type == typ {
			return true
		}
	}
	return false
}

// assertSimplifyText runs the text form over the same fixture and checks the header, file, smell and totals line.
func assertSimplifyText(t *testing.T, f simplifyFile) {
	t.Helper()
	var out, errb bytes.Buffer
	if code := RunSimplify([]string{"--base", "HEAD"}, &out, &errb); code != 0 {
		t.Fatalf("text exit %d: %s", code, errb.String())
	}
	want := fmt.Sprintf("Findings: %d (complexity %d, quality %d)", len(f.Complexity)+len(f.Quality.Smells), len(f.Complexity), len(f.Quality.Smells))
	for _, s := range []string{"Simplify Check — 1 files, threshold medium", "fx.go", "long_comment", want} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("text output missing %q:\n%s", s, out.String())
		}
	}
}

func TestRunSimplifyChangedFiles(t *testing.T) {
	dir := gitFixture(t)
	hosttest.WriteRel(t, dir, "fx.go", longGo())
	hosttest.WriteRel(t, dir, "notes.txt", "changed\n")

	r := runSimplifyJSON(t, "--base", "HEAD")
	if len(r.Files) != 1 || r.Files[0].File != "fx.go" {
		t.Fatalf("files = %+v, want only fx.go (notes.txt is not source)", r.Files)
	}
	f := r.Files[0]
	if !hasSmell(f, "long_comment") {
		t.Errorf("smells = %+v, want a long_comment", f.Quality.Smells)
	}
	if len(f.Complexity) == 0 {
		t.Errorf("want a complexity finding for the %d-line function", 60)
	}
	if r.Summary.Files != 1 || r.Summary.Complexity != len(f.Complexity) || r.Summary.Quality != len(f.Quality.Smells) {
		t.Errorf("summary %+v disagrees with the file entry", r.Summary)
	}

	assertSimplifyText(t, f)
}

func TestRunSimplifyUntrackedAndExplicitPath(t *testing.T) {
	dir := gitFixture(t)
	hosttest.WriteRel(t, dir, "fresh.go", longGo())

	r := runSimplifyJSON(t, "--base", "HEAD")
	if len(r.Files) != 1 || r.Files[0].File != "fresh.go" {
		t.Fatalf("untracked new file not found: %+v", r.Files)
	}
	// An explicit path ignores git state, so the unchanged committed file is checked too.
	r = runSimplifyJSON(t, "fx.go")
	if len(r.Files) != 1 || r.Files[0].File != "fx.go" || hasSmell(r.Files[0], "long_comment") {
		t.Fatalf("explicit path run = %+v, want clean fx.go only", r.Files)
	}
}

func TestRunSimplifyNoSourceChanges(t *testing.T) {
	dir := gitFixture(t)
	hosttest.WriteRel(t, dir, "notes.txt", "changed\n")

	var out, errb bytes.Buffer
	if code := RunSimplify([]string{"--base", "HEAD"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, want 0: %s", code, errb.String())
	}
	if strings.TrimSpace(out.String()) != "No changed source files." {
		t.Errorf("stdout = %q", out.String())
	}

	out.Reset()
	if code := RunSimplify([]string{"--base", "HEAD", "--json"}, &out, &errb); code != 0 {
		t.Fatalf("json exit %d", code)
	}
	if got := out.String(); !strings.Contains(got, `"files": []`) && !strings.Contains(got, `"files":[]`) {
		t.Errorf("json files must be [] not null: %s", got)
	}
}

func TestRunSimplifyBadThreshold(t *testing.T) {
	var out, errb bytes.Buffer
	if code := RunSimplify([]string{"--threshold", "nope"}, &out, &errb); code != 2 {
		t.Fatalf("exit %d, want 2", code)
	}
	if !strings.Contains(errb.String(), "invalid choice") {
		t.Errorf("stderr = %q", errb.String())
	}
}

func simplicityFindings(path, before, after string) []string {
	return SimplicityFindingsWithBaseline(path, after, func() (string, bool) { return before, true })
}

func TestSimplicityFindings(t *testing.T) {
	noisy := cleanGo + "\n// old prose line one\n// old prose line two\nfunc Old() int { return 1 }\n"
	shifted := "// header\n// header2\n\n" + strings.Replace(noisy, "return a + b", "return a + b + 0", 1)
	cases := []struct {
		name, path, before, after string
		want                      []string // substrings, one per expected finding
	}{
		{"clean to comment block", "fx.go", cleanGo, cleanGo + "\n// first\n// second\nfunc Z() {}\n", []string{"long_comment"}},
		{"noisy plus unrelated shifting edit", "fx.go", noisy, shifted, nil},
		{"noisy plus one new block", "fx.go", noisy, shifted + "\n// new one\n// new two\nfunc N() {}\n", []string{"long_comment"}},
		{"unsupported ext", "notes.md", cleanGo, cleanGo + "\n// a\n// b\n", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := simplicityFindings(c.path, c.before, c.after)
			if len(got) != len(c.want) {
				t.Fatalf("got %d findings %q, want %d", len(got), got, len(c.want))
			}
			for i, w := range c.want {
				if !strings.Contains(got[i], w) {
					t.Errorf("finding %d = %q, want it to contain %q", i, got[i], w)
				}
			}
		})
	}
	if got := simplicityFindings("fx.go", longGo(), longGo()); len(got) != 0 {
		t.Errorf("identical before/after reported %q", got)
	}
}

// An unreadable file must be reported with a non-zero exit, never dropped as clean.
func TestRunSimplifyReportsUnreadableFile(t *testing.T) {
	hosttest.SkipOnWindows(t, "symlinks")
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "gone.go"), filepath.Join(dir, "b.go")); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := RunSimplify([]string{dir}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stdout.String(), "ANALYSIS FAILED") || !strings.Contains(stderr.String(), "b.go") {
		t.Fatalf("code %d stdout %q stderr %q, want 1 with the failure reported", code, stdout.String(), stderr.String())
	}
}

func TestChangedNamesRejectsOptionBase(t *testing.T) {
	// Validation must happen before invoking git, even outside a repository.
	names, err := changedNames(t.TempDir(), "--output=unexpected")
	if err == nil || !strings.Contains(err.Error(), "invalid base") {
		t.Fatalf("names = %v, error = %v; want invalid base error before running git", names, err)
	}
	if len(names) != 0 {
		t.Fatalf("names = %v, want none for an option-like base", names)
	}
}

func runSimplifyFail(t *testing.T) (int, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := RunSimplify([]string{"--fail", "--base", "HEAD"}, &out, &errb)
	return code, out.String() + errb.String()
}

func TestRunSimplifyFailNewViolations(t *testing.T) {
	longLine := "// " + strings.Repeat("x", 130)
	cases := []struct {
		name, add, want string
		fail            bool
	}{
		{"stacked block", "\n// one\n// two\nfunc A() {}\n", "Comment block has 2 lines", true},
		{"long comment", "\n" + longLine + "\nfunc A() {}\n", "Comment line is", true},
		{"long function", longGo()[len(cleanGo):], "is 6", true},
		{"go directive", "\n//go:noinline\n//nolint:all\nfunc A() {}\n", "", false},
		{"gotcha block", "\n// Gotcha: one\n// two\nfunc A() {}\n", "", false},
		{"deprecated block", "\n// Deprecated: one\n// two\nfunc A() {}\n", "", false},
		{"single comment", "\n// one line\nfunc A() {}\n", "", false},
	}
	dir := gitFixture(t) // one repo for all cases: each case rewrites fx.go whole
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			hosttest.WriteRel(t, dir, "fx.go", cleanGo+c.add)
			code, out := runSimplifyFail(t)
			if (code == 1) != c.fail || !strings.Contains(out, c.want) {
				t.Fatalf("code=%d want fail=%v containing %q:\n%s", code, c.fail, c.want, out)
			}
		})
	}
}

func TestRunSimplifyFailIgnoresUntouchedDebt(t *testing.T) {
	dir := gitFixture(t)
	hosttest.WriteRel(t, dir, "fx.go", longGo())
	hosttest.In(t, dir, "commit", "-qam", "debt")
	hosttest.WriteRel(t, dir, "fx.go", strings.Replace(longGo(), "a + b", "b + a", 1))
	if code, out := runSimplifyFail(t); code != 0 {
		t.Fatalf("existing debt failed the run (code %d):\n%s", code, out)
	}
	hosttest.WriteRel(t, dir, "fx.go", strings.Replace(longGo(), "x += 3\n", "x += 4\n", 1))
	if code, out := runSimplifyFail(t); code != 1 || !strings.Contains(out, "'Long' is") {
		t.Fatalf("edit inside the long function must fail (code %d):\n%s", code, out)
	}
}

func TestRunSimplifyFailRenameKeepsExistingDebt(t *testing.T) {
	for _, sub := range []string{"", "sub"} {
		t.Run("from "+sub, func(t *testing.T) {
			dir := gitFixture(t)
			hosttest.WriteRel(t, dir, filepath.Join(sub, "fx2.go"), longGo())
			hosttest.In(t, dir, "add", ".")
			hosttest.In(t, dir, "commit", "-qm", "debt")
			hosttest.In(t, dir, "mv", filepath.Join(sub, "fx2.go"), filepath.Join(sub, "fy.go"))
			t.Chdir(filepath.Join(dir, sub))
			if code, out := runSimplifyFail(t); code != 0 {
				t.Fatalf("a pure rename reported existing debt (code %d):\n%s", code, out)
			}
		})
	}
}

func TestRunSimplifyFailStackedBlock(t *testing.T) {
	dir := gitFixture(t)
	hosttest.WriteRel(t, dir, "fx.go", cleanGo+"\n// one\n// two\nfunc A() {}\n")
	hosttest.In(t, dir, "commit", "-qam", "stack")
	hosttest.WriteRel(t, dir, "fx.go", cleanGo+"\n// one\n// 2nd\nfunc A() {}\n")
	if code, out := runSimplifyFail(t); code != 0 {
		t.Fatalf("editing a pre-existing stack failed (code %d):\n%s", code, out)
	}
	hosttest.WriteRel(t, dir, "fx.go", cleanGo+"\n// one\n// 2nd\n// three\nfunc A() {}\n")
	if code, out := runSimplifyFail(t); code != 1 || !strings.Contains(out, "3 lines") {
		t.Fatalf("growing a stack must fail (code %d):\n%s", code, out)
	}
}

func TestRunSimplifyFailRejectsJSONAndThreshold(t *testing.T) {
	for _, a := range [][]string{{"--fail", "--json"}, {"--fail", "--threshold", "strict"}} {
		var out, errb bytes.Buffer
		if code := RunSimplify(a, &out, &errb); code != 2 {
			t.Errorf("%v: code %d, want 2", a, code)
		}
	}
}
