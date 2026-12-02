//go:build autofill

package waves

import (
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/lanes/adapter"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// init links the brief renderer and lane opener/cleaner that plans' automatic fill calls (-tags autofill only).
func init() {
	plans.RenderTaskBrief = func(agentName, task, planTask, verify string, owns []string) (string, error) {
		return agent.RenderBrief(agent.BriefInput{Task: task, Agent: agentName, Owned: owns, PlanTask: planTask,
			Verify: cmp.Or(verify, StaticVerify(owns))})
	}
	plans.PlaceLane = placeLane
	plans.CleanLane = cleanLane
}

// placeLane opens (or resumes) lane name of the repo at root and returns its directory.
func placeLane(root, name string) (string, error) {
	repo, err := worktree.ResolveRepo(root)
	if err != nil {
		return "", err
	}
	head, err := proc.RunGit(context.Background(), root, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	l, err := (&laneSet{}).open(repo, name, name, strings.TrimSpace(head), nil, io.Discard) // open blockers hold a task, so none to stack on
	return l.dir, err
}

// cleanLane: dryRun says lane name is absent or holds no work; else it removes a clean lane.
func cleanLane(root, name string, dryRun bool) bool {
	repo, err := worktree.ResolveRepo(root)
	if err != nil {
		return false
	}
	dir := filepath.Join(repo.Root, name)
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return true // no lane on disk holds nothing
	}
	if dryRun { // a lane holding a leaf's work (unlanded commits or uncommitted edits) keeps its task claimed
		ctx := context.Background()
		main, err := proc.RunGit(ctx, repo.Main, "rev-parse", "HEAD")
		n, cerr := proc.RunGit(ctx, dir, "rev-list", "--count", "HEAD", "--not", strings.TrimSpace(main))
		dirty, derr := proc.RunGit(ctx, dir, "status", "--porcelain")
		return err == nil && cerr == nil && derr == nil && strings.TrimSpace(n) == "0" && strings.TrimSpace(dirty) == ""
	}
	res, err := adapter.HandleRemove(context.Background(), adapter.RemoveInput{
		WorktreePath: dir, CWD: repo.Main, DeleteBranch: true, IsInUse: worktree.InUseBy,
	})
	return err == nil && len(res.Removed) > 0
}
