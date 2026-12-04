package doctor

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/lane/gitx"
	"github.com/edotau/claude-code/internal/flow/lane/refs"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// Repository reads git plumbing with optional locks disabled; stale means no non-prunable linked checkout.
func Repository(repo string) Check {
	return NewCheck("git", "git", func(ctx context.Context) []Finding {
		branch, err := proc.Git(ctx, repo, "--no-optional-locks", "branch", "--show-current")
		if err != nil {
			return []Finding{finding(StatusWarn, "repository branch unavailable", "not a repository or git failed", "")}
		}
		row := finding(StatusOK, "current branch: "+branch, "", "")
		if branch == "" {
			row = finding(StatusWarn, "HEAD is detached", "", "")
		}
		out := []Finding{row}
		trees, err := gitx.WorktreeList(ctx, repo)
		if err != nil {
			return append(out, finding(StatusWarn, "linked worktrees unavailable", "", ""))
		}
		out = append(out, finding(StatusOK, fmt.Sprintf("linked worktrees: %d", max(0, len(trees)-1)), "", ""))
		return append(out, staleBranches(ctx, repo, trees)...)
	})
}

func staleBranches(ctx context.Context, repo string, trees []gitx.Worktree) []Finding {
	all, err := refs.ListRefs(ctx, repo, "refs/")
	if err != nil {
		return []Finding{finding(StatusWarn, "lane branches unavailable", "", "")}
	}
	lanes, problems := recordedBranches(ctx, repo, all)
	attached := attachedBranches(trees)
	var out []Finding
	for _, ref := range slices.Sorted(maps.Keys(all)) {
		branch, head := strings.CutPrefix(ref, "refs/heads/")
		if !head || attached[ref] {
			continue
		}
		if !lanes[branch] && !strings.HasPrefix(branch, "worktree-") && !strings.HasPrefix(branch, "lane-") {
			continue
		}
		out = append(out, finding(StatusWarn, "stale lane branch: "+branch, "no non-prunable worktree; not deleted", ""))
	}
	if len(out) == 0 {
		out = append(out, finding(StatusOK, "no stale lane branches", "recorded lanes and worktree-/lane- branch names", ""))
	}
	return append(out, problems...)
}

// attachedBranches keys the checked-out branch refs of every non-prunable worktree.
func attachedBranches(trees []gitx.Worktree) map[string]bool {
	attached := map[string]bool{}
	for _, tree := range trees {
		if !tree.Prunable {
			attached[tree.Branch] = true
		}
	}
	return attached
}

func recordedBranches(ctx context.Context, repo string, all map[string]string) (map[string]bool, []Finding) {
	branches := map[string]bool{}
	var out []Finding
	for _, ref := range slices.Sorted(maps.Keys(all)) {
		if !strings.HasPrefix(ref, refs.LanesPrefix) || !strings.HasSuffix(ref, "/meta") {
			continue
		}
		var lane subagents.Lane
		_, exists, err := refs.ReadJSON(ctx, repo, ref, &lane)
		if err != nil || !exists || lane.Branch == "" {
			out = append(out, finding(StatusWarn, "lane metadata unreadable", "", ""))
			continue
		}
		branches[strings.TrimPrefix(lane.Branch, "refs/heads/")] = true
	}
	return branches, out
}
