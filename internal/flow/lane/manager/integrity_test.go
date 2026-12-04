package manager_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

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

func TestAttributionDetection(t *testing.T) {
	for _, bad := range []string{
		"feat: change\n\nCo-Authored-By: Claude <bot@example.invalid>",
		"Generated with Codex",
		"fix 🤖",
	} {
		if got := manager.Attribution(bad); got == "" {
			t.Fatalf("Attribution missed %q", bad)
		}
	}
	if got := manager.Attribution("fix: tighten lane lifecycle"); got != "" {
		t.Fatalf("Attribution flagged clean message: %q", got)
	}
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
