package manager_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/lane/gitx"
	"github.com/edotau/claude-code/internal/flow/lane/manager"
)

func initManagerRepo(t *testing.T) (string, string) {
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
	repo := filepath.Join(root, "repo")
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
	return root, repo
}

func TestLaneCreateCommitEnqueueRemove(t *testing.T) {
	root, repo := initManagerRepo(t)
	ctx := t.Context()
	lane, err := manager.Create(ctx, manager.CreateOpts{
		Repo: repo, Slug: "demo", Target: "main", Root: filepath.Join(root, "wt"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if loaded, _, ok, err := manager.Load(ctx, repo, "demo"); err != nil || !ok || loaded.Path != lane.Path {
		t.Fatalf("Load = %+v, %v, %v", loaded, ok, err)
	}
	if err := os.WriteFile(filepath.Join(lane.Path, "note.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Commit(ctx, lane.Path, "   "); err == nil {
		t.Fatal("Commit accepted blank message")
	}
	if _, err := manager.Commit(ctx, lane.Path, "add note\n\nCo-Authored-By: Claude <a@b>"); err == nil {
		t.Fatal("Commit accepted AI-attribution footer")
	}
	tip, err := manager.Commit(ctx, lane.Path, "add note")
	if err != nil || tip == "" {
		t.Fatalf("Commit = %q, %v", tip, err)
	}
	if _, err := manager.Commit(ctx, lane.Path, "empty"); !errors.Is(err, manager.ErrNothingToCommit) {
		t.Fatalf("second Commit err = %v; want ErrNothingToCommit", err)
	}
	entry, err := manager.Enqueue(ctx, repo, "demo")
	if err != nil || entry.TipOID != tip {
		t.Fatalf("Enqueue = %+v, %v", entry, err)
	}
	states, err := manager.Inspect(ctx, repo)
	if err != nil || len(states) != 1 || states[0].Ahead != 1 || !states[0].Queued || states[0].Dirty {
		t.Fatalf("Inspect = %+v, %v", states, err)
	}
	if err := manager.Remove(ctx, repo, "demo", false); err == nil {
		t.Fatal("unforced Remove deleted unmerged lane")
	}
	if err := manager.Remove(ctx, repo, "demo", true); err != nil {
		t.Fatal(err)
	}
}

func TestReviewFixSingleWorktreeReuse(t *testing.T) {
	root, repo := initManagerRepo(t)
	ctx, wtRoot := t.Context(), filepath.Join(root, "wt")
	first, err := manager.Create(ctx, manager.CreateOpts{Repo: repo, Slug: "w10-review-fixes", Target: "main", Root: wtRoot})
	if err != nil || first.Role != subagents.LaneReview {
		t.Fatalf("Create first = (%+v, %v); want role %q", first, err, subagents.LaneReview)
	}
	for _, slug := range []string{"w11-review-fixes-2", "w12-review-fixes-3"} {
		next, err := manager.Create(ctx, manager.CreateOpts{Repo: repo, Slug: ids.LaneName(slug), Target: "main", Root: wtRoot})
		if err != nil || next.Name != first.Name || next.Path != first.Path {
			t.Fatalf("Create(%s) = (%+v, %v); want reused (%s, %s)", slug, next, err, first.Name, first.Path)
		}
	}
	if states, err := manager.Inspect(ctx, repo); err != nil || len(states) != 1 {
		t.Fatalf("Inspect = %d lanes (%v); want 1 reused review-fix lane", len(states), err)
	}
	cmd := exec.CommandContext(ctx, "git", "commit", "--quiet", "--allow-empty", "-m", "advance main")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("advance main: %v\n%s", err, out)
	}
	reusedLane, reused, err := manager.Ensure(ctx, manager.CreateOpts{
		Repo: repo, Slug: "w13-review-fixes-4", Target: "main", Root: wtRoot,
	})
	if err != nil || !reused || reusedLane.Name != first.Name {
		t.Fatalf("Ensure = (%+v, reused=%v, err=%v); want reused %s", reusedLane, reused, err, first.Name)
	}
	mainHead, err := gitx.RevParse(ctx, repo, "refs/heads/main")
	if err != nil {
		t.Fatal(err)
	}
	if laneHead, err := gitx.RevParse(ctx, reusedLane.Path, "HEAD"); err != nil || laneHead != mainHead {
		t.Fatalf("reused lane HEAD = %s (%v); want fast-forwarded main %s", laneHead, err, mainHead)
	}
	if err := manager.Remove(ctx, repo, string(first.Name), false); err != nil {
		t.Fatal(err)
	}
}

func TestRestackRebaseAndConflictDrop(t *testing.T) {
	root, repo := initManagerRepo(t)
	ctx, wtRoot := t.Context(), filepath.Join(root, "wt")
	commitFile := func(dir, name, body, msg string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"add", name}, {"commit", "--quiet", "-m", msg}} {
			cmd := exec.CommandContext(ctx, "git", args...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
	}
	commitFile(repo, "shared.txt", "base\n", "seed shared")
	lane, err := manager.Create(ctx, manager.CreateOpts{Repo: repo, Slug: "review-fixes", Target: "main", Root: wtRoot})
	if err != nil {
		t.Fatal(err)
	}
	commitFile(lane.Path, "fix.txt", "polish\n", "lane polish")
	commitFile(repo, "other.txt", "task2\n", "main disjoint")
	res, err := manager.Restack(ctx, repo, lane, "main")
	if err != nil || res.Action != "rebased" {
		t.Fatalf("disjoint Restack = (%+v, %v); want rebased", res, err)
	}
	commitFile(lane.Path, "shared.txt", "lane-edit\n", "lane shared")
	commitFile(repo, "shared.txt", "main-rewrite\n", "main shared")
	res, err = manager.Restack(ctx, repo, lane, "main")
	if err != nil || res.Action != "conflict_dropped" || len(res.ConflictedFiles) != 1 || res.ConflictedFiles[0] != "shared.txt" {
		t.Fatalf("conflicted Restack = (%+v, %v); want conflict_dropped on shared.txt", res, err)
	}
	if err := manager.Remove(ctx, repo, "review-fixes", false); err != nil {
		t.Fatal(err)
	}
}

func TestRestackFastForwardAndDirtySkip(t *testing.T) {
	root, repo := initManagerRepo(t)
	ctx, wtRoot := t.Context(), filepath.Join(root, "wt")
	lane, err := manager.Create(ctx, manager.CreateOpts{Repo: repo, Slug: "review-fixes", Target: "main", Root: wtRoot})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "advance.txt"), []byte("v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "advance.txt"}, {"commit", "--quiet", "-m", "advance main"}} {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	res, err := manager.Restack(ctx, repo, lane, "main")
	if err != nil || res.Action != "fast_forwarded" {
		t.Fatalf("clean behind Restack = (%+v, %v), want fast_forwarded", res, err)
	}
	dirtyPath := filepath.Join(lane.Path, "wip.txt")
	if err := os.WriteFile(dirtyPath, []byte("keep-me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "advance2.txt"), []byte("v3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "advance2.txt"}, {"commit", "--quiet", "-m", "advance main 2"}} {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	res, err = manager.Restack(ctx, repo, lane, "main")
	if err != nil || res.Action != "dirty_skipped" {
		t.Fatalf("dirty Restack = (%+v, %v), want dirty_skipped", res, err)
	}
	if raw, err := os.ReadFile(dirtyPath); err != nil || string(raw) != "keep-me\n" {
		t.Fatalf("uncommitted wip.txt lost or altered: (%q, %v)", raw, err)
	}
	if err := manager.Remove(ctx, repo, "review-fixes", true); err != nil {
		t.Fatal(err)
	}
}
