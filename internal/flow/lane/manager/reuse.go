package manager

import (
	"context"
	"os"
	"strings"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/lane/gitx"
	"github.com/edotau/claude-code/internal/flow/lane/refs"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// IsReviewFixSlug reports whether slug names a review-fix worktree lane that must share one worktree across rounds.
func IsReviewFixSlug(slug string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(slug)), "review-fix")
}

func shouldReuse(opts CreateOpts) bool {
	return opts.Reuse || opts.Role == subagents.LaneReview || IsReviewFixSlug(string(opts.Slug))
}

// Ensure returns an existing reusable worktree (syncing it to target if clean and merged) or creates a new lane.
func Ensure(ctx context.Context, opts CreateOpts) (subagents.Lane, bool, error) {
	target := strings.TrimPrefix(opts.Target, "refs/heads/")
	if target == "" {
		var err error
		if target, err = currentBranch(ctx, opts.Repo); err != nil {
			return subagents.Lane{}, false, err
		}
	}
	if existing, ok, err := findReusableLane(ctx, opts, target); err != nil {
		return subagents.Lane{}, false, err
	} else if ok {
		if err := syncReusedLane(ctx, opts.Repo, existing, target); err != nil {
			return existing, true, err
		}
		return existing, true, nil
	}
	lane, err := createNew(ctx, opts)
	return lane, false, err
}

func findReusableLane(ctx context.Context, opts CreateOpts, target string) (subagents.Lane, bool, error) {
	if opts.Slug.IsValid() {
		if existing, _, ok, err := Load(ctx, opts.Repo, opts.Slug); err != nil {
			return subagents.Lane{}, false, err
		} else if ok && dirExists(existing.Path) {
			return existing, true, nil
		}
	}
	if opts.Role != subagents.LaneReview && !IsReviewFixSlug(string(opts.Slug)) {
		return subagents.Lane{}, false, nil
	}
	states, err := Inspect(ctx, opts.Repo)
	if err != nil {
		return subagents.Lane{}, false, err
	}
	for _, st := range states {
		if st.Status != status.LaneOpen || !dirExists(st.Path) {
			continue
		}
		if st.Target != "" && st.Target != target {
			continue
		}
		if st.Role == subagents.LaneReview || IsReviewFixSlug(string(st.Name)) {
			return st.Lane, true, nil
		}
	}
	return subagents.Lane{}, false, nil
}

// syncReusedLane fast-forwards a clean merged worktree to target and drops stale receipts for the next fix round.
func syncReusedLane(ctx context.Context, repo string, lane subagents.Lane, target string) error {
	if target == "" || lane.Branch == "" {
		return nil
	}
	entries, err := gitx.StatusPorcelain(ctx, lane.Path)
	if err != nil || len(entries) > 0 {
		return err
	}
	tip, ok, err := refs.ReadRef(ctx, repo, "refs/heads/"+lane.Branch)
	if err != nil || !ok {
		return err
	}
	merged, err := gitx.IsAncestor(ctx, repo, tip, "refs/heads/"+target)
	if err != nil || !merged {
		return err
	}
	if _, err := proc.Git(ctx, lane.Path, "merge", "--ff-only", "refs/heads/"+target); err != nil {
		return err
	}
	if err := dropRef(ctx, repo, refs.LandedRef(lane.Name), ""); err != nil {
		return err
	}
	return dropRef(ctx, repo, refs.EjectedRef(lane.Name), "")
}

func dirExists(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
