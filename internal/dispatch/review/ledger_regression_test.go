//go:build regression

package review

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/core/status"
)

func initReviewGitRepo(t *testing.T, dir string) {
	t.Helper()
	run := func(cwd string, args ...string) {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = cwd
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run(filepath.Dir(dir), "init", "--quiet", "--initial-branch=main", "--template=", dir)
	run(dir, "config", "user.name", "Tester")
	run(dir, "config", "user.email", "tester@example.invalid")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(dir, "add", "a.txt")
	run(dir, "commit", "-q", "-m", "init")
}

func TestOpenLedgerLinkedWorktreesShareCommonRepoRegression(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repoA := filepath.Join(root, "repo-a")
	repoB := filepath.Join(root, "repo-b")
	repoC := filepath.Join(root, "repo-c")
	initReviewGitRepo(t, repoA)
	initReviewGitRepo(t, repoC)

	cmd := exec.CommandContext(t.Context(), "git", "worktree", "add", "-q", "-b", "wt-b", repoB)
	cmd.Dir = repoA
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v\n%s", err, out)
	}

	stateDir := filepath.Join(root, "state")
	patchID := "0123456789abcdef0123456789abcdef01234567"
	cfgA := Config{Repo: repoA, StateDir: stateDir, Base: "main", Head: "HEAD", Bar: status.SeverityMedium, Rounds: 1}
	ledger, err := openLedger(cfgA, patchID)
	if err != nil {
		t.Fatalf("openLedger repoA: %v", err)
	}
	if err := WriteLedger(stateDir, ledger); err != nil {
		t.Fatalf("WriteLedger: %v", err)
	}

	cfgB := cfgA
	cfgB.Repo = repoB
	if _, err := openLedger(cfgB, patchID); err != nil {
		t.Fatalf("openLedger linked worktree repoB failed: %v", err)
	}

	cfgC := cfgA
	cfgC.Repo = repoC
	own, err := openLedger(cfgC, patchID)
	if err != nil || own.Repo != repoC || own.ID == ledger.ID {
		t.Fatalf("openLedger unrelated repoC = (%+v, %v), want a ledger of its own", own.Review, err)
	}
	kept, _ := filepath.Glob(filepath.Join(stateDir, "reviews", "other", patchID+"-*.json"))
	if len(kept) != 1 {
		t.Fatalf("repoA's ledger kept as %v, want one file", kept)
	}
}
