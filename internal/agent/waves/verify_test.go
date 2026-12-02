package waves

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/inspect"
	"github.com/edotau/claude-code/internal/platform/hosttest"
)

// repoTemplates holds one committed repo per distinct file set; verifyRepo copies it instead of running git per test.
var (
	repoTemplates   = map[string]string{}
	repoTemplatesMu sync.Mutex
	repoTemplateDir string
)

// verifyRepo makes a git repo holding files (path to content), committed once, and returns its root.
func verifyRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	return repoFromTemplate(t, files, func(dir string) {
		verifyGit(t, dir, "init", "-q")
		for p, body := range files {
			verifyWrite(t, dir, p, body)
		}
		verifyGit(t, dir, "add", ".")
		verifyGit(t, dir, "-c", "user.email=t@t", "-c", "user.name=t", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "base")
	})
}

// repoFromTemplate builds the repo for files once with build, then returns a fresh copy of it for every call.
func repoFromTemplate(t *testing.T, files map[string]string, build func(dir string)) string {
	t.Helper()
	keys := make([]string, 0, len(files))
	for p, body := range files {
		keys = append(keys, p+"\x00"+body)
	}
	slices.Sort(keys)
	key := strings.Join(keys, "\x01")
	tmpl := lockedTemplate(t, key, build)
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(tmpl)); err != nil {
		t.Fatal(err)
	}
	return dir
}

func verifyGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func verifyWrite(t *testing.T, dir, rel, body string) {
	t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// verifyDiff is a Diff stand-in that prints rep as JSON and returns exit.
func verifyDiff(rep inspect.DiffReport, exit int, got *inspect.DiffOptions) func(inspect.DiffOptions) int {
	return func(o inspect.DiffOptions) int {
		if got != nil {
			*got = o
		}
		_ = json.NewEncoder(o.Out).Encode(rep)
		return exit
	}
}

// verifyOutside asserts CheckUnion exits CheckExitOutside (or 0 when want is nil) with exactly the want paths outside.
func verifyOutside(t *testing.T, in CheckUnionInput, label string, want []string) {
	t.Helper()
	res, err := CheckUnion(CheckEnv{}, in)
	wantExit := 0
	if want != nil {
		wantExit = CheckExitOutside
	}
	if err != nil || res.Exit != wantExit || (want == nil && len(res.Outside) != 0) ||
		(want != nil && !slices.Equal(res.Outside, want)) {
		t.Fatalf("%s: exit %d outside %v err %v", label, res.Exit, res.Outside, err)
	}
}

func TestVerifyUnionOutsideOnlyWhenFingerprintChanged(t *testing.T) {
	dir := verifyRepo(t, map[string]string{"in/a.txt": "a\n", "dirty/pre.txt": "p\n", "other/o.txt": "o\n"})
	verifyWrite(t, dir, "in/a.txt", "a2\n")
	verifyWrite(t, dir, "dirty/pre.txt", "p2\n")
	fp, err := checkHashObject(dir, "dirty/pre.txt")
	if err != nil || fp == "" {
		t.Fatalf("fingerprint: %q %v", fp, err)
	}
	in := CheckUnionInput{Dir: dir, Packages: []CheckPackage{{ID: "1.1", Owns: []string{"in"}}}, Launch: map[string]string{"dirty/pre.txt": fp}}

	verifyOutside(t, in, "unchanged pre-existing dirt", nil)
	verifyWrite(t, dir, "dirty/pre.txt", "p3\n")
	verifyOutside(t, in, "changed pre-existing file", []string{"dirty/pre.txt"})
	verifyWrite(t, dir, "dirty/pre.txt", "p2\n")
	verifyWrite(t, dir, "other/o.txt", "o2\n")
	verifyOutside(t, in, "clean-at-launch file edited", []string{"other/o.txt"})
}

func TestVerifyUnionPeerCommitIsNotAStray(t *testing.T) {
	dir := verifyRepo(t, map[string]string{"in/a.txt": "a\n", "other/o.txt": "o\n", "other/p.txt": "p\n"})
	head, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	in := CheckUnionInput{Dir: dir, Base: strings.TrimSpace(string(head)), Packages: []CheckPackage{{ID: "1.1", Owns: []string{"in"}}}}
	commit := func(msg string) {
		verifyGit(t, dir, "add", "-A")
		verifyGit(t, dir, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "-m", msg)
	}

	verifyWrite(t, dir, "other/o.txt", "o2\n")
	commit("feat: peer\n\nTask: plan 2.1")
	verifyOutside(t, in, "peer commit with a Task trailer", nil)
	verifyWrite(t, dir, "other/p.txt", "p2\n")
	verifyOutside(t, in, "leaf leaves an unowned file dirty", []string{"other/p.txt"})
	commit("leaf commit without a trailer")
	verifyOutside(t, in, "commit without a Task trailer", []string{"other/p.txt"})
	verifyWrite(t, dir, "other/o.txt", "o3\n")
	verifyOutside(t, in, "dirty on top of a peer commit", []string{"other/o.txt", "other/p.txt"})
}

func TestVerifyUnionGateFailureAndScope(t *testing.T) {
	var got inspect.DiffOptions
	rep := inspect.DiffReport{Gates: []inspect.GateResult{{Name: "go test", Status: "FAIL"}}, Outside: []string{"x.go"}}
	diff := verifyDiff(rep, 1, nil)
	env := CheckEnv{Diff: func(o inspect.DiffOptions) int {
		if o.Check {
			got = o
		}
		return diff(o)
	}}
	res, err := CheckUnion(env, CheckUnionInput{
		Dir: "/r", Base: "abc", Packages: []CheckPackage{{ID: "1.1", Owns: []string{"a.go", "b_test.go", "c.md"}}}})
	if err != nil || res.Exit != CheckExitGate {
		t.Fatalf("exit %d err %v, want %d", res.Exit, err, CheckExitGate)
	}
	if !got.Check || got.Base != "abc" || !got.JSON {
		t.Fatalf("diff options %+v", got)
	}
	want := []string{"a.go", "b_test.go", "c.md", "a_test.go"}
	if !slices.Equal(got.Paths, want) {
		t.Fatalf("paths %v, want %v", got.Paths, want)
	}
	if _, err := CheckUnion(CheckEnv{}, CheckUnionInput{Dir: "/r"}); err == nil {
		t.Fatal("empty union must be an error")
	}
	usage := CheckEnv{Diff: func(o inspect.DiffOptions) int { io.WriteString(o.Err, "bad path\n"); return inspect.DiffExitUsage }}
	if _, err := CheckUnion(usage, CheckUnionInput{Dir: "/r", Packages: []CheckPackage{{ID: "1.1", Owns: []string{"a"}}}}); err == nil ||
		!strings.Contains(err.Error(), "bad path") {
		t.Fatalf("usage exit error = %v", err)
	}
}

// verifyPackages is a Diff stand-in: the union call (Check) reports union, other calls the report of their Verify id.
func verifyPackages(union inspect.DiffReport, byID map[string]inspect.DiffReport) func(inspect.DiffOptions) int {
	return func(o inspect.DiffOptions) int {
		rep := union
		if !o.Check {
			rep = byID[o.Verify]
		}
		_ = json.NewEncoder(o.Out).Encode(rep)
		return 0
	}
}

// verifyWindow is the report of a dispatch that ran from sec start to sec end and saw outside as outside its scope.
func verifyWindow(start, end int, outside ...string) inspect.DiffReport {
	at := func(sec int) string { return time.Unix(1_700_000_000+int64(sec), 0).UTC().Format(time.RFC3339) }
	return inspect.DiffReport{Outside: outside, Verify: &inspect.VerifyReport{Start: at(start), End: at(end)}}
}

func verifyModTimes(sec int) func(string, string) (time.Time, error) {
	return func(string, string) (time.Time, error) {
		if sec < 0 {
			return time.Time{}, nil
		}
		return time.Unix(1_700_000_000+int64(sec), 0), nil
	}
}

func TestVerifyEachPackageIsCheckedAgainstItsOwnFiles(t *testing.T) {
	pkgs := []CheckPackage{{ID: "1.1", Dispatch: "a", Owns: []string{"a.go"}}, {ID: "1.2", Dispatch: "b", Owns: []string{"b.go"}}}
	run := func(a, b inspect.DiffReport, mtime int, pkgs []CheckPackage) CheckUnionResult {
		t.Helper()
		env := CheckEnv{Diff: verifyPackages(inspect.DiffReport{}, map[string]inspect.DiffReport{"a": a, "b": b}),
			ModTime: verifyModTimes(mtime)}
		res, err := CheckUnion(env, CheckUnionInput{Dir: "/r", Packages: pkgs})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	// b.go changed at sec 50, after package 1.2 ended (sec 30) and while package 1.1 ran: 1.1 wrote it.
	res := run(verifyWindow(40, 60, "b.go"), verifyWindow(0, 30), 50, pkgs)
	want := CheckViolation{Package: "1.1", File: "b.go", Owners: []string{"1.2"}}
	if res.Exit != CheckExitOutside || len(res.Violations) != 1 || !slices.Equal(res.Violations[0].Owners, want.Owners) ||
		res.Violations[0].Package != want.Package || res.Violations[0].File != want.File || len(res.Unattributed) != 0 {
		t.Fatalf("cross-package write: %+v", res)
	}
	// The same change inside its owner's own window is the owner's write, even while the other package ran.
	scopedRival := []CheckPackage{{ID: "1.1", Dispatch: "a", Owns: []string{"a.go"}, Scoped: true}, pkgs[1]}
	res = run(verifyWindow(0, 60, "b.go"), verifyWindow(40, 60), 50, scopedRival)
	if res.Exit != 0 || len(res.Violations)+len(res.Unattributed) != 0 {
		t.Fatalf("owner write: %+v", res)
	}
	// With a rival that was not refused the file running in the same window, the writer cannot be told: exit 3.
	res = run(verifyWindow(0, 60, "b.go"), verifyWindow(40, 60), 50, pkgs)
	if res.Exit != CheckExitOutside || !slices.Equal(res.Unattributed, []string{"b.go"}) || len(res.Violations) != 0 {
		t.Fatalf("parallel unscoped rival: %+v", res)
	}
	// No window for the owner, or no write time, or no package running then: unattributed, never passed.
	noOwnerRun := []CheckPackage{pkgs[0], {ID: "1.2", Owns: []string{"b.go"}}}
	for label, got := range map[string]CheckUnionResult{
		"owner without dispatch": run(verifyWindow(40, 60, "b.go"), inspect.DiffReport{}, 50, noOwnerRun),
		"nobody ran then":        run(verifyWindow(40, 60, "b.go"), verifyWindow(0, 30), 90, pkgs),
		"file gone":              run(verifyWindow(40, 60, "b.go"), verifyWindow(0, 30), -1, pkgs),
	} {
		if got.Exit != CheckExitOutside || !slices.Equal(got.Unattributed, []string{"b.go"}) || len(got.Violations) != 0 {
			t.Errorf("%s: %+v", label, got)
		}
	}
}

func TestVerifyPackageWithoutOwnsIsAnError(t *testing.T) {
	_, err := CheckUnion(CheckEnv{}, CheckUnionInput{Dir: "/r", Packages: []CheckPackage{{ID: "1.1"}}})
	if err == nil || !strings.Contains(err.Error(), "1.1") {
		t.Fatalf("package without owns: %v", err)
	}
}

func TestVerifyRoutingProof(t *testing.T) {
	var got inspect.DiffOptions
	rep := inspect.DiffReport{Verify: &inspect.VerifyReport{ID: "job-1", Agent: "opencode", Model: "m", Route: "prod",
		Mismatch: true, Mismatches: []string{"model: asked for \"x\", ran \"m\""}}}
	res, err := RoutingProof(CheckEnv{Diff: verifyDiff(rep, 1, &got)}, "/r", "job-1")
	if err != nil || !res.Mismatch || res.Agent != "opencode" || len(res.Mismatches) != 1 {
		t.Fatalf("result %+v err %v", res, err)
	}
	if got.Verify != "job-1" || got.Check {
		t.Fatalf("diff options %+v: want Verify set and no gates", got)
	}
	rep.Verify.Mismatch = false
	if res, err = RoutingProof(CheckEnv{Diff: verifyDiff(rep, 0, nil)}, "/r", "job-1"); err != nil || res.Mismatch {
		t.Fatalf("clean routing: %+v %v", res, err)
	}
	if _, err = RoutingProof(CheckEnv{Diff: verifyDiff(inspect.DiffReport{}, 0, nil)}, "/r", "job-2"); err == nil {
		t.Fatal("a report without a verify section must be an error")
	}
}

func TestVerifyGateRefusesGitWrites(t *testing.T) {
	for _, cmd := range []string{"git commit -m x", "go test ./... && git add .", "git -C /tmp/r push", "git --no-pager stash",
		"cd x; git checkout -- .", "xargs git reset", "git -c a=b rebase main", "git clean -fd", "git merge x", "git restore ."} {
		if GateRefusal(cmd) == nil {
			t.Errorf("%q must be refused", cmd)
		}
	}
	for _, cmd := range []string{"go test ./internal/...", "git diff --stat", "git log --grep commit", "git status --short",
		"git diff HEAD -- docs/add.md", "make lint"} {
		if err := GateRefusal(cmd); err != nil {
			t.Errorf("%q refused: %v", cmd, err)
		}
	}
	ran := false
	env := CheckEnv{Exec: func(context.Context, string, string, []string, io.Writer) (int, error) { ran = true; return 0, nil }}
	out := filepath.Join(t.TempDir(), "gate.txt")
	if _, err := GateRun(context.Background(), env, GateInput{Cmd: "git commit -m x", OutPath: out}); err == nil || ran {
		t.Fatalf("refused gate: err %v, ran %v", err, ran)
	}
	if _, err := os.Stat(out); err == nil {
		t.Fatal("refused gate must not create its output file")
	}
}

func verifyGateTail(t *testing.T, res GateResult) {
	t.Helper()
	if len(res.Tail) != GateTailLines || res.Tail[0] != "63" || res.Tail[len(res.Tail)-2] != "base=abc123" ||
		res.Tail[len(res.Tail)-1] != "last" {
		t.Fatalf("tail %d lines %q..%q", len(res.Tail), res.Tail[0], res.Tail[len(res.Tail)-2:])
	}
	full, err := os.ReadFile(res.Saved)
	if err != nil || strings.Count(string(full), "\n") != 101 || !strings.HasPrefix(string(full), "1\n") {
		t.Fatalf("saved output: %d lines, err %v", strings.Count(string(full), "\n"), err)
	}
}

func TestVerifyGateRunTailAndExit(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "sub", "wave-1.txt")
	res, err := GateRun(context.Background(), CheckEnv{}, GateInput{Dir: dir, OutPath: out, Env: []string{"BASE=abc123"},
		Cmd: "seq 1 100; echo \"base=$BASE\" >&2; printf last; exit 5"})
	if err != nil || res.Exit != 5 {
		t.Fatalf("exit %d err %v, want 5", res.Exit, err)
	}
	verifyGateTail(t, res)
	if ok, err := GateRun(context.Background(), CheckEnv{}, GateInput{Dir: dir, OutPath: out, Cmd: "echo 1"}); err != nil ||
		ok.Exit != 0 || !slices.Equal(ok.Tail, []string{"1"}) {
		t.Fatalf("passing gate: %+v %v", ok, err)
	}
}

func TestVerifyNoOwnerFileNamesTheOnlyPackageRunning(t *testing.T) {
	run := func(a, b inspect.DiffReport) CheckUnionResult {
		t.Helper()
		union := inspect.DiffReport{Outside: []string{"c.go"}}
		env := CheckEnv{Diff: verifyPackages(union, map[string]inspect.DiffReport{"a": a, "b": b}), ModTime: verifyModTimes(50)}
		res, err := CheckUnion(env, CheckUnionInput{Dir: "/r", Packages: []CheckPackage{
			{ID: "1.1", Dispatch: "a", Owns: []string{"a.go"}}, {ID: "1.2", Dispatch: "b", Owns: []string{"b.go"}}}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := run(verifyWindow(40, 60, "c.go"), verifyWindow(0, 30, "c.go"))
	if res.Exit != CheckExitOutside || !slices.Equal(res.Outside, []string{"c.go"}) || len(res.Violations) != 1 ||
		res.Violations[0].Package != "1.1" || res.Violations[0].File != "c.go" || len(res.Violations[0].Owners) != 0 {
		t.Fatalf("one package running: %+v", res)
	}
	if res = run(verifyWindow(40, 60, "c.go"), verifyWindow(40, 60, "c.go")); len(res.Violations) != 0 || res.Exit != CheckExitOutside {
		t.Fatalf("two packages running must stay unnamed: %+v", res)
	}
}

// verifyWrote is rep with the files its dispatch recorded as written, under the repo /r.
func verifyWrote(rep inspect.DiffReport, files ...string) inspect.DiffReport {
	abs := make([]string, len(files))
	for i, f := range files {
		abs[i] = "/r/" + f
	}
	rep.Verify.Wrote = &abs
	return rep
}

// verifyWant is what a CheckUnion run must report: its exit, violating package, unnamed files, unrecorded packages.
type verifyWant struct {
	exit     int
	violator string
	unattr   []string
	fallback []string
}

// check fails t unless res reports w exactly.
func (w verifyWant) check(t *testing.T, res CheckUnionResult) {
	t.Helper()
	var got string
	if len(res.Violations) == 1 {
		got = res.Violations[0].Package
	}
	if res.Exit != w.exit || got != w.violator || len(res.Violations) > 1 ||
		!slices.Equal(res.Unattributed, w.unattr) || !slices.Equal(res.Fallback, w.fallback) {
		t.Fatalf("result %+v, want %+v", res, w)
	}
}

// Two leaves run in overlapping windows; the recorded writes name the writer where the last-write time cannot.
func TestVerifyOverlappingLeavesUseRecordedWrites(t *testing.T) {
	scoped := []CheckPackage{{ID: "1.1", Dispatch: "a", Owns: []string{"a.go"}, Scoped: true},
		{ID: "1.2", Dispatch: "b", Owns: []string{"b.go"}}}
	open := []CheckPackage{{ID: "1.1", Dispatch: "a", Owns: []string{"a.go"}}, scoped[1]}
	// b.go changed at sec 50 inside both windows; 1.1 is scoped (its Edit/Write are denied), 1.2 owns b.go.
	cases := []struct {
		name string
		a, b inspect.DiffReport
		pkgs []CheckPackage
		want verifyWant
	}{
		{"scoped leaf wrote the owner's file by shell, owner did not",
			verifyWrote(verifyWindow(0, 60, "b.go"), "b.go"), verifyWrote(verifyWindow(40, 60)), scoped,
			verifyWant{exit: CheckExitOutside, violator: "1.1"}},
		{"both listed the file: the owner's record wins",
			verifyWrote(verifyWindow(0, 60, "b.go"), "b.go"), verifyWrote(verifyWindow(40, 60), "b.go"), scoped,
			verifyWant{}},
		{"only the owner listed it, an unscoped rival ran in the same window",
			verifyWrote(verifyWindow(0, 60, "b.go")), verifyWrote(verifyWindow(40, 60), "b.go"), open, verifyWant{}},
		{"a leaf with no record is judged by its window and named",
			verifyWindow(0, 60, "b.go"), verifyWrote(verifyWindow(40, 60), "b.go"), open,
			verifyWant{exit: CheckExitOutside, unattr: []string{"b.go"}, fallback: []string{"1.1"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := CheckEnv{Diff: verifyPackages(inspect.DiffReport{}, map[string]inspect.DiffReport{"a": c.a, "b": c.b}),
				ModTime: verifyModTimes(50)}
			res, err := CheckUnion(env, CheckUnionInput{Dir: "/r", Packages: c.pkgs})
			if err != nil {
				t.Fatal(err)
			}
			c.want.check(t, res)
		})
	}
}

// Recorded writes are absolute and resolved; they match `agents diff` paths even when the repo dir is a symlink.
func TestVerifyRecordedWritesResolveSymlinkedRepo(t *testing.T) {
	hosttest.SkipOnWindows(t, "symlinks")
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skip("no symlinks:", err)
	}
	resolved, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	files := []string{filepath.Join(resolved, "x", "a.go"), "/elsewhere/b.go"}
	got := checkWrote(link, &files)
	if len(got) != 1 || !got["x/a.go"] {
		t.Fatalf("checkWrote = %v, want only x/a.go (an outside path never matches a repo file)", got)
	}
	cut := append(files, agent.WroteTruncated)
	if checkWrote(link, &cut) != nil {
		t.Fatal("a list cut at its cap must fall back: it cannot rule a file out")
	}
	if checkWrote(link, nil) != nil {
		t.Fatal("no record must stay nil: that is the fallback signal")
	}
}

// An owned file matches through a symlinked repo root whichever form the root and the owns take.
func TestVerifyOwnedFileMatchesThroughSymlinkedRoot(t *testing.T) {
	real := verifyRepo(t, map[string]string{"in/a.txt": "a\n", "other/o.txt": "o\n"})
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skip("cannot create a symlink here:", err)
	}
	resolved, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	verifyWrite(t, link, "in/a.txt", "a2\n")
	in := CheckUnionInput{Dir: link, Packages: []CheckPackage{{ID: "1.1", Owns: []string{filepath.Join(resolved, "in")}}}}
	verifyOutside(t, in, "owned file, resolved owns under a symlinked root", nil)
	in.Packages[0].Owns = []string{filepath.Join(link, "in")}
	verifyOutside(t, in, "owned file, symlinked owns under a symlinked root", nil)
	verifyWrite(t, link, "other/o.txt", "o2\n")
	verifyOutside(t, in, "unowned file still outside", []string{"other/o.txt"})

	abs := filepath.Join(resolved, "in", "a.txt")
	fps, err := fingerprintFiles(link, []string{abs, filepath.Join(link, "in", "a.txt")})
	if err != nil || fps[0] == FingerprintAbsent || fps[0] != fps[1] {
		t.Fatalf("fingerprint of an owned path in either form: %q %v", fps, err)
	}
	outsideDir := t.TempDir()
	if err := os.Symlink(outsideDir, filepath.Join(resolved, "esc")); err != nil {
		t.Fatal(err)
	}
	if _, err := fingerprintFiles(link, []string{"esc/x.txt"}); err == nil {
		t.Fatal("a path through a symlinked directory that leaves the repo was accepted")
	}
	if err := os.Symlink(abs, filepath.Join(resolved, "in", "lnk")); err != nil {
		t.Fatal(err)
	}
	if got := relFiles(link, []CheckViolation{{File: filepath.Join(resolved, "in", "lnk")}}); got[0].File != "in/lnk" {
		t.Fatalf("relFiles of a symlink leaf = %q, want in/lnk", got[0].File)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "f"), filepath.Join(resolved, "leaf")); err != nil {
		t.Fatal(err)
	}
	if _, err := fingerprintFiles(link, []string{"leaf"}); err == nil {
		t.Fatal("a symlink file that leaves the repo was accepted")
	}
	if got := relFiles(link, []CheckViolation{{File: abs}}); got[0].File != "in/a.txt" {
		t.Fatalf("relFiles = %q, want in/a.txt", got[0].File)
	}
}

// Three leaves run at once in one checkout, each wrote only its own file, and every list also holds its peers' writes.
func TestVerifyThreeParallelLeavesEachOwnTheirFiles(t *testing.T) {
	pkgs := []CheckPackage{{ID: "1.1", Dispatch: "a", Owns: []string{"a.go"}, Scoped: true},
		{ID: "1.2", Dispatch: "b", Owns: []string{"b.go"}, Scoped: true},
		{ID: "1.3", Dispatch: "c", Owns: []string{"c.go"}, Scoped: true}}
	all := []string{"a.go", "b.go", "c.go"}
	// leaf is the report of the leaf owning own, which saw every other changed file as outside its scope.
	leaf := func(own string, wrote ...string) inspect.DiffReport {
		outside := slices.DeleteFunc(slices.Clone(all), func(f string) bool { return f == own })
		return verifyWrote(verifyWindow(0, 60, outside...), wrote...)
	}
	withD := append(slices.Clone(all), "d.go")
	cases := []struct {
		name    string
		union   inspect.DiffReport
		a, b, c inspect.DiffReport
		want    verifyWant
	}{
		{"every list holds all three files", inspect.DiffReport{},
			leaf("a.go", all...), leaf("b.go", all...), leaf("c.go", all...), verifyWant{}},
		{"every list holds one peer's file", inspect.DiffReport{},
			leaf("a.go", "a.go", "b.go"), leaf("b.go", "b.go", "c.go"), leaf("c.go", "c.go", "a.go"), verifyWant{}},
		{"1.2 wrote a.go by shell and its owner never listed it", inspect.DiffReport{},
			leaf("a.go", "b.go"), leaf("b.go", all...), leaf("c.go", "c.go"),
			verifyWant{exit: CheckExitOutside, violator: "1.2"}},
		{"d.go belongs to nobody: reported whoever listed it", inspect.DiffReport{Outside: []string{"d.go"}},
			leaf("a.go", withD...), leaf("b.go", withD...), leaf("c.go", withD...), verifyWant{exit: CheckExitOutside}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := CheckEnv{Diff: verifyPackages(c.union, map[string]inspect.DiffReport{"a": c.a, "b": c.b, "c": c.c}),
				ModTime: verifyModTimes(50)}
			res, err := CheckUnion(env, CheckUnionInput{Dir: "/r", Packages: pkgs})
			if err != nil {
				t.Fatal(err)
			}
			c.want.check(t, res)
		})
	}
}

// TestGateBashRunsPinnedRTKUnderChildPath: a gate env whose PATH has no rtk still runs the pinned one.
func TestGateBashRunsPinnedRTKUnderChildPath(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "rtk")
	hosttest.WriteExec(t, bin, "#!/bin/sh\nif [ \"$1\" = rewrite ]; then printf 'rtk %s' \"$3\"; exit 0; fi\necho pinned-ran\n")
	t.Setenv("HARNESS_RTK_BIN", bin)
	for _, v := range []string{"CODEMODE", "CLAUDE_CODE_EXPERIMENTAL_CODE_MODE", "OPENCODE_EXPERIMENTAL_CODE_MODE"} {
		t.Setenv(v, "off") // code mode skips the rtk rewrite, so an inherited value would fail this test
	}
	t.Setenv("PATH", filepath.Dir(bin)+string(os.PathListSeparator)+os.Getenv("PATH"))
	var out strings.Builder
	exit, err := gateBash(context.Background(), t.TempDir(), "git status", []string{"PATH=/usr/bin:/bin"}, &out)
	if err != nil || exit != 0 || !strings.Contains(out.String(), "pinned-ran") {
		t.Fatalf("exit = %d, err = %v, output = %q", exit, err, out.String())
	}
}

// lockedTemplate returns the template dir for key, building it once; the deferred unlock survives a t.Fatal in build.
func lockedTemplate(t *testing.T, key string, build func(dir string)) string {
	t.Helper()
	repoTemplatesMu.Lock()
	defer repoTemplatesMu.Unlock()
	tmpl, ok := repoTemplates[key]
	if ok {
		return tmpl
	}
	if repoTemplateDir == "" {
		dir, err := os.MkdirTemp("", "waves-repo-")
		if err != nil {
			t.Fatal(err)
		}
		repoTemplateDir = dir
	}
	// build in a scratch dir and rename on success, so a fatal build leaves no half-made numbered template
	scratch, err := os.MkdirTemp(repoTemplateDir, "build-")
	if err != nil {
		t.Fatal(err)
	}
	built := false
	defer func() {
		if !built {
			_ = os.RemoveAll(scratch)
		}
	}()
	build(scratch)
	tmpl = filepath.Join(repoTemplateDir, strconv.Itoa(len(repoTemplates)))
	if err := os.Rename(scratch, tmpl); err != nil {
		t.Fatal(err)
	}
	built = true
	repoTemplates[key] = tmpl
	return tmpl
}
