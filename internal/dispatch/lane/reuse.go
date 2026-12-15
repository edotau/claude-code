package lane

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

// RestackResult summarizes how Restack synchronized a reused worktree lane against its target branch.
type RestackResult struct {
	Action          string   `json:"action"` // up_to_date, fast_forwarded, rebased, conflict_dropped, dirty_skipped
	BeforeOID       string   `json:"before_oid"`
	AfterOID        string   `json:"after_oid"`
	ConflictedFiles []string `json:"conflicted_files,omitempty"`
}

// IsReviewFixSlug reports whether slug names a review-fix worktree lane that must share one worktree across rounds.
func IsReviewFixSlug(slug string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(slug)), "review-fix")
}

func shouldReuse(opts CreateOpts) bool {
	return opts.Reuse || opts.Role == subagents.LaneReview || IsReviewFixSlug(string(opts.Slug))
}

// Ensure returns an existing reusable worktree (restacking it to target when clean) or creates a new lane.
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
		if _, err := Restack(ctx, opts.Repo, existing, target); err != nil {
			return existing, true, err
		}
		return existing, true, nil
	}
	lane, err := createNew(ctx, opts)
	return lane, false, err
}

// SyncTarget fast-forwards or cleanly merges target into ln under the branch leader, preserving landed SHAs.
func SyncTarget(ctx context.Context, repo string, ln subagents.Lane, target string) (RestackResult, error) {
	target = strings.TrimPrefix(cmp.Or(target, ln.Target), "refs/heads/")
	if target == "" {
		var err error
		if target, err = currentBranch(ctx, repo); err != nil {
			return RestackResult{}, err
		}
	}
	if ln.Branch == "" {
		return RestackResult{Action: "up_to_date"}, nil
	}
	leader, _, err := AcquireLeader(ctx, repo, ln.Branch)
	if errors.Is(err, ErrLeaderBusy) {
		return RestackResult{Action: "leader_busy"}, nil
	}
	if err != nil {
		return RestackResult{}, err
	}
	defer func() { _ = leader.Release(context.WithoutCancel(ctx)) }()
	return syncTargetLocked(ctx, repo, ln, target)
}

func syncTargetLocked(ctx context.Context, repo string, ln subagents.Lane, target string) (RestackResult, error) {
	laneRef := "refs/heads/" + ln.Branch
	laneTip, err := gitx.RevParse(ctx, repo, laneRef+"^{commit}")
	if err != nil {
		return RestackResult{}, err
	}
	targetTip, err := gitx.RevParse(ctx, repo, "refs/heads/"+target+"^{commit}")
	if err != nil {
		return RestackResult{}, err
	}
	base, err := gitx.MergeBase(ctx, repo, laneTip, targetTip)
	if err != nil || base == targetTip {
		return RestackResult{Action: "up_to_date", BeforeOID: laneTip, AfterOID: laneTip}, err
	}
	if dirExists(ln.Path) {
		if entries, err := gitx.StatusPorcelain(ctx, ln.Path); err != nil || len(entries) > 0 {
			return RestackResult{Action: "dirty_skipped", BeforeOID: laneTip, AfterOID: laneTip}, err
		}
	}
	nextTip, action, overlap, err := nextSyncCommit(ctx, repo, ln.Branch, target, base, laneTip, targetTip)
	if err != nil || action == "conflict_deferred" {
		return RestackResult{Action: action, BeforeOID: laneTip, AfterOID: laneTip, ConflictedFiles: overlap}, err
	}
	if err := gitx.CAS(ctx, repo, laneRef, nextTip, laneTip); err != nil {
		return RestackResult{}, err
	}
	if dirExists(ln.Path) {
		if _, err := proc.Git(ctx, ln.Path, "read-tree", "-m", "-u", laneTip, nextTip); err != nil {
			return RestackResult{}, err
		}
	}
	return RestackResult{Action: action, BeforeOID: laneTip, AfterOID: nextTip}, nil
}

func nextSyncCommit(
	ctx context.Context, repo, branch, target, base, laneTip, targetTip string,
) (string, string, []string, error) {
	if base == laneTip {
		return targetTip, "fast_forwarded", nil, nil
	}
	merged, err := gitx.MergeTree(ctx, repo, laneTip, targetTip)
	if err != nil {
		return "", "", nil, err
	}
	if merged.Conflicted {
		targetFiles, err := gitx.DiffNames(ctx, repo, base, targetTip)
		if err != nil {
			return "", "", nil, err
		}
		laneFiles, err := gitx.DiffNames(ctx, repo, base, laneTip)
		if err != nil {
			return "", "", nil, err
		}
		return "", "conflict_deferred", intersectFiles(targetFiles, laneFiles), nil
	}
	nextTip, err := commitTree(ctx, repo, merged.Tree, laneTip, targetTip, "Sync "+branch+" with "+target)
	return nextTip, "merged_target", nil, err
}

// Restack aligns a clean lane with target using FastForward, MergeTree+RebaseOnto, or clean conflict-drop onto target.
func Restack(ctx context.Context, repo string, lane subagents.Lane, target string) (RestackResult, error) {
	target = strings.TrimPrefix(cmp.Or(target, lane.Target), "refs/heads/")
	if target == "" {
		var err error
		if target, err = currentBranch(ctx, repo); err != nil {
			return RestackResult{}, err
		}
	}
	if lane.Branch == "" {
		return RestackResult{Action: "up_to_date"}, nil
	}
	laneTip, err := gitx.RevParse(ctx, repo, "refs/heads/"+lane.Branch+"^{commit}")
	if err != nil {
		return RestackResult{}, err
	}
	targetTip, err := gitx.RevParse(ctx, repo, "refs/heads/"+target+"^{commit}")
	if err != nil {
		return RestackResult{}, err
	}
	if laneTip == targetTip {
		return RestackResult{Action: "up_to_date", BeforeOID: laneTip, AfterOID: laneTip}, clearLaneReceipts(ctx, repo, lane)
	}
	if aheadOnly, err := gitx.IsAncestor(ctx, repo, targetTip, laneTip); err != nil {
		return RestackResult{}, err
	} else if aheadOnly {
		return RestackResult{Action: "up_to_date", BeforeOID: laneTip, AfterOID: laneTip}, nil
	}
	if entries, err := gitx.StatusPorcelain(ctx, lane.Path); err != nil || len(entries) > 0 {
		return RestackResult{Action: "dirty_skipped", BeforeOID: laneTip, AfterOID: laneTip}, err
	}
	return restackClean(ctx, repo, lane, targetTip, laneTip)
}

func restackClean(ctx context.Context, repo string, lane subagents.Lane, targetTip, laneTip string) (RestackResult, error) {
	merged, err := gitx.IsAncestor(ctx, repo, laneTip, targetTip)
	if err != nil {
		return RestackResult{}, err
	}
	if merged {
		if err := gitx.FastForward(ctx, lane.Path, targetTip); err != nil {
			return RestackResult{}, err
		}
		return RestackResult{Action: "fast_forwarded", BeforeOID: laneTip, AfterOID: targetTip},
			clearLaneReceipts(ctx, repo, lane)
	}
	probe, err := gitx.MergeTree(ctx, repo, targetTip, laneTip)
	if err != nil {
		return RestackResult{}, err
	}
	mb, err := gitx.MergeBase(ctx, repo, targetTip, laneTip)
	if err != nil {
		return RestackResult{}, err
	}
	if !probe.Conflicted {
		if err := gitx.RebaseOnto(ctx, lane.Path, targetTip, mb); err != nil {
			return RestackResult{}, err
		}
		afterTip, err := gitx.RevParse(ctx, lane.Path, "HEAD")
		if err != nil {
			return RestackResult{}, err
		}
		return RestackResult{Action: "rebased", BeforeOID: laneTip, AfterOID: afterTip},
			clearLaneReceipts(ctx, repo, lane)
	}
	return dropConflictedLane(ctx, repo, lane, mb, targetTip, laneTip)
}

// dropConflictedLane re-points a verified-clean review lane to targetTip when newer target commits supersede its hunks.
func dropConflictedLane(
	ctx context.Context, repo string, lane subagents.Lane, mb, targetTip, laneTip string,
) (RestackResult, error) {
	targetFiles, err := gitx.DiffNames(ctx, repo, mb, targetTip)
	if err != nil {
		return RestackResult{}, err
	}
	laneFiles, err := gitx.DiffNames(ctx, repo, mb, laneTip)
	if err != nil {
		return RestackResult{}, err
	}
	overlap := intersectFiles(targetFiles, laneFiles)
	if _, err := proc.Git(ctx, lane.Path, "checkout", "-B", lane.Branch, targetTip); err != nil {
		return RestackResult{}, err
	}
	return RestackResult{
		Action: "conflict_dropped", BeforeOID: laneTip, AfterOID: targetTip, ConflictedFiles: overlap,
	}, clearLaneReceipts(ctx, repo, lane)
}

func clearLaneReceipts(ctx context.Context, repo string, lane subagents.Lane) error {
	if err := dropRef(ctx, repo, gitx.LandedRef(lane.Name), ""); err != nil {
		return err
	}
	return dropRef(ctx, repo, gitx.EjectedRef(lane.Name), "")
}

func intersectFiles(a, b []string) []string {
	set := make(map[string]bool, len(a))
	for _, f := range a {
		set[f] = true
	}
	var out []string
	for _, f := range b {
		if set[f] {
			out = append(out, f)
		}
	}
	slices.Sort(out)
	return out
}

func findReusableLane(ctx context.Context, opts CreateOpts, target string) (subagents.Lane, bool, error) {
	if opts.Slug.IsValid() {
		if existing, _, ok, err := Load(ctx, opts.Repo, opts.Slug); err != nil {
			return subagents.Lane{}, false, err
		} else if ok && dirExists(existing.Path) {
			if mismatchedTarget(opts, existing, target) {
				return existing, false, fmt.Errorf("lane %s exists with target %s, not %s (%s)", existing.Name,
					existing.Target, target, existing.Path)
			}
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

// mismatchedTarget reports a work lane of the requested name that lands elsewhere; review lanes keep their reuse.
func mismatchedTarget(opts CreateOpts, existing subagents.Lane, target string) bool {
	if opts.Role == subagents.LaneReview || IsReviewFixSlug(string(opts.Slug)) {
		return false
	}
	return existing.Target != "" && existing.Target != target
}

func dirExists(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
