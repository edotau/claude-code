package lane_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/dispatch/lane"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

func initSweepRepo(t *testing.T) (string, string, string, string) {
	t.Helper()
	for _, entry := range os.Environ() {
		if k, v, _ := strings.Cut(entry, "="); strings.HasPrefix(k, "GIT_") {
			t.Setenv(k, v)
			_ = os.Unsetenv(k)
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("USERPROFILE", filepath.Join(root, "home"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_ATTR_NOSYSTEM", "1")
	repo, lanes := filepath.Join(root, "repo"), filepath.Join(root, "lanes")
	run := func(dir string, args ...string) {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run(root, "init", "--quiet", "--initial-branch=main", "--template=", repo)
	run(repo, "config", "user.name", "Tester")
	run(repo, "config", "user.email", "tester@example.invalid")
	run(repo, "commit", "--quiet", "--allow-empty", "-m", "init")
	live, dead := filepath.Join(lanes, "live"), filepath.Join(lanes, "dead")
	run(repo, "worktree", "add", "--quiet", "-b", "live-br", live, "HEAD")
	run(repo, "worktree", "add", "--quiet", "-b", "dead-br", dead, "HEAD")
	return repo, lanes, live, dead
}

func TestSweepDryRunAndLiveProtection(t *testing.T) {
	repo, lanes, live, dead := initSweepRepo(t)
	pid := os.Getpid()
	start, err := proc.StartTime(pid)
	if err != nil {
		t.Fatal(err)
	}
	owners := map[string]lane.SweepOwner{
		live: {PID: pid, Start: start},
		dead: {PID: pid, Start: "expired-start-token"},
	}
	dry, err := lane.Sweep(t.Context(), repo, lane.SweepOptions{Root: lanes, Target: "main", Owners: owners, DryRun: true})
	if err != nil || !dry.DryRun || !slices.Equal(dry.Removed, []string{dead}) {
		t.Fatalf("DryRun Sweep = %+v, %v", dry, err)
	}
	if _, err := os.Stat(dead); err != nil {
		t.Fatalf("DryRun removed %s: %v", dead, err)
	}
	report, err := lane.Sweep(t.Context(), repo, lane.SweepOptions{Root: lanes, Target: "main", Owners: owners})
	if err != nil || !slices.Equal(report.Removed, []string{dead}) || !slices.Equal(report.Branches, []string{"refs/heads/dead-br"}) {
		t.Fatalf("Sweep = %+v, %v", report, err)
	}
	if _, err := os.Stat(dead); !os.IsNotExist(err) {
		t.Fatalf("dead worktree still exists: %v", err)
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatalf("live worktree was removed: %v", err)
	}
}

func TestInspectSkipsDeletedBranchAndSweepDropsOrphanRefs(t *testing.T) {
	ctx := t.Context()
	root, repo := initManagerRepo(t)
	wtRoot := filepath.Join(root, "wt")
	ln, err := lane.Create(ctx, lane.CreateOpts{Repo: repo, Slug: "done-lane", Target: "main", Root: wtRoot})
	if err != nil {
		t.Fatalf("lane.Create: %v", err)
	}
	if err := gitx.WorktreeRemove(ctx, repo, ln.Path, false); err != nil {
		t.Fatalf("WorktreeRemove: %v", err)
	}
	if err := gitx.BranchDelete(ctx, repo, "refs/heads/"+ln.Branch, false); err != nil {
		t.Fatalf("BranchDelete: %v", err)
	}
	states, err := lane.Inspect(ctx, repo)
	if err != nil || len(states) != 1 || states[0].Status != status.LaneRemoved || states[0].Problem != "" {
		t.Fatalf("Inspect after branch delete = %+v, %v; want removed with no problem", states, err)
	}
	if _, err := lane.Sweep(ctx, repo, lane.SweepOptions{Root: wtRoot, Target: "main", DryRun: true}); err != nil {
		t.Fatalf("Sweep dry-run: %v", err)
	}
	if _, _, ok, err := lane.Load(ctx, repo, ln.Name); err != nil || !ok {
		t.Fatalf("DryRun dropped meta ref: ok=%v err=%v", ok, err)
	}
	if _, err := lane.Sweep(ctx, repo, lane.SweepOptions{Root: wtRoot, Target: "main"}); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if states, err := lane.Inspect(ctx, repo); err != nil || len(states) != 0 {
		t.Fatalf("Inspect after sweep = %+v, %v; want 0 orphan lanes", states, err)
	}
}
