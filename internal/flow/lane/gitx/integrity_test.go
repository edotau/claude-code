package gitx_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/flow/lane/gitx"
)

func initGitRepo(t *testing.T) (string, string, string) {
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
	runGit(t, root, "init", "--quiet", "--initial-branch=main", "--template=", repo)
	runGit(t, repo, "config", "user.name", "Tester")
	runGit(t, repo, "config", "user.email", "tester@example.invalid")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "add", "a.txt")
	runGit(t, repo, "commit", "--quiet", "-m", "initial")
	return root, repo, runGit(t, repo, "rev-parse", "HEAD")
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestPlumbingIntegrity(t *testing.T) {
	_, repo, base := initGitRepo(t)
	if _, err := gitx.RevParse(t.Context(), repo, "--all"); err == nil {
		t.Fatal("RevParse accepted option-like revision")
	}
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "add", "b.txt")
	runGit(t, repo, "commit", "--quiet", "-m", "second")
	head, err := gitx.RevParse(t.Context(), repo, "HEAD")
	if err != nil || head == base {
		t.Fatalf("RevParse HEAD = %q, %v", head, err)
	}
	if mb, err := gitx.MergeBase(t.Context(), repo, base, head); err != nil || mb != base {
		t.Fatalf("MergeBase = %q, %v; want %q", mb, err, base)
	}
	if ok, err := gitx.IsAncestor(t.Context(), repo, base, head); err != nil || !ok {
		t.Fatalf("IsAncestor(base, head) = %v, %v", ok, err)
	}
	if ok, err := gitx.IsAncestor(t.Context(), repo, head, base); err != nil || ok {
		t.Fatalf("IsAncestor(head, base) = %v, %v; want false, nil", ok, err)
	}
	names, err := gitx.DiffNames(t.Context(), repo, base, head)
	if err != nil || !slices.Equal(names, []string{"b.txt"}) {
		t.Fatalf("DiffNames = %v, %v", names, err)
	}
	if err := os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	status, err := gitx.StatusPorcelain(t.Context(), repo)
	if err != nil || !slices.Contains(status, "?? untracked.txt") {
		t.Fatalf("StatusPorcelain = %v, %v", status, err)
	}
}

func TestWorktreeLifecycle(t *testing.T) {
	root, repo, _ := initGitRepo(t)
	if err := gitx.WorktreeAdd(t.Context(), repo, gitx.AddSpec{Branch: "x"}); err == nil {
		t.Fatal("WorktreeAdd accepted empty path")
	}
	wt := filepath.Join(root, "wt-feat")
	if err := gitx.WorktreeAdd(t.Context(), repo, gitx.AddSpec{Path: wt, Branch: "-bad", NewBranch: true}); err == nil {
		t.Fatal("WorktreeAdd accepted dash-prefixed branch")
	}
	if err := gitx.WorktreeAdd(t.Context(), repo, gitx.AddSpec{Path: wt, Branch: "feat", NewBranch: true}); err != nil {
		t.Fatal(err)
	}
	trees, err := gitx.WorktreeList(t.Context(), repo)
	if err != nil || len(trees) != 2 || trees[1].Branch != "refs/heads/feat" {
		t.Fatalf("WorktreeList = %+v, %v", trees, err)
	}
	if err := gitx.WorktreeRemove(t.Context(), repo, wt, false); err != nil {
		t.Fatal(err)
	}
	if err := gitx.BranchDelete(t.Context(), repo, "feat", false); err != nil {
		t.Fatal(err)
	}
}
