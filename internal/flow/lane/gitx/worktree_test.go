package gitx_test

import (
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/flow/lane/gitx"
)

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
