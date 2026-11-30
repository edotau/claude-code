package claude

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// laneRepo makes a git repo, chdirs into it (restored on cleanup), and returns its canonical path.
func laneRepo(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	dir := paths.Canon(t.TempDir())
	hosttest.In(t, dir, "init", "-q")
	hosttest.In(t, dir, "commit", "--allow-empty", "-q", "-m", "init")
	orig, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(orig) })
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func captureStderr(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = orig }()
	f()
	_ = w.Close()
	buf := make([]byte, 1<<16)
	n, _ := r.Read(buf)
	return string(buf[:n])
}

func TestEnterLaneChdirsAndSetsPWD(t *testing.T) {
	laneRepo(t)
	t.Setenv("PWD", "/stale")
	warn := captureStderr(t, func() { enterLane("quick-enter") })
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(cwd) != "quick-enter" {
		t.Fatalf("cwd = %q, want the quick-enter lane (stderr %q)", cwd, warn)
	}
	if got := os.Getenv("PWD"); !paths.SamePath(got, cwd) {
		t.Errorf("PWD = %q, want %q", got, cwd)
	}
}

func TestEnterLaneFailureStartsInPlace(t *testing.T) {
	dir := laneRepo(t)
	t.Setenv("PWD", dir)
	warn := captureStderr(t, func() { enterLane("bad/../name") })
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if !paths.SamePath(cwd, dir) {
		t.Errorf("cwd = %q, want unchanged %q", cwd, dir)
	}
	if !strings.Contains(warn, "starting in place") {
		t.Errorf("want a starting-in-place warning, got %q", warn)
	}
}

func TestEnterLaneOutsideRepoStartsInPlace(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := paths.Canon(t.TempDir())
	orig, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(orig) })
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	warn := captureStderr(t, func() { enterLane("quick-nowhere") })
	cwd, _ := os.Getwd()
	if !paths.SamePath(cwd, dir) {
		t.Errorf("cwd = %q, want unchanged %q", cwd, dir)
	}
	if !strings.Contains(warn, "starting in place") {
		t.Errorf("want a starting-in-place warning, got %q", warn)
	}
}

func TestSetLaneEmptyNameHasNoEffect(t *testing.T) {
	plan := &agent.Plan{}
	setLane(plan, "")
	if plan.Lane != "" || plan.Before != nil {
		t.Errorf("empty name must leave the plan alone, got Lane %q Before set %v", plan.Lane, plan.Before != nil)
	}
}

func TestSetLaneNamedEntersOnBefore(t *testing.T) {
	laneRepo(t)
	plan := &agent.Plan{}
	setLane(plan, "quick-before")
	if plan.Lane != "quick-before" || plan.Before == nil {
		t.Fatalf("plan not set: Lane %q", plan.Lane)
	}
	plan.Before()
	cwd, _ := os.Getwd()
	if filepath.Base(cwd) != "quick-before" {
		t.Errorf("cwd = %q, want the lane", cwd)
	}
}

func TestSetLaneAbsolutizesRelativeAddDir(t *testing.T) {
	repo := laneRepo(t)
	plan := &agent.Plan{Argv: []string{"--add-dir", "../shared", "--settings=s.json"}}
	setLane(plan, "quick-rel")
	plan.Before()
	if want := filepath.Join(repo, "../shared"); plan.Argv[1] != filepath.Clean(want) {
		t.Errorf("--add-dir = %q, want %q", plan.Argv[1], filepath.Clean(want))
	}
	if want := "--settings=" + filepath.Join(repo, "s.json"); plan.Argv[2] != want {
		t.Errorf("settings = %q, want %q", plan.Argv[2], want)
	}
}
