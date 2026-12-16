package docsweep

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/dispatch/lane"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/analyze"
	"github.com/edotau/claude-code/internal/tools/gitx"
	"github.com/edotau/claude-code/internal/workflow"
)

const (
	BuiltinScope      = "docsweep.scope"
	BuiltinMergeLanes = "docsweep.merge_lanes"
	BuiltinReport     = "docsweep.report"
	BuiltinFinish     = "docsweep.finish"
)

// RegisterBuiltins binds the typed doc-sweep workflow builtins onto reg.
func RegisterBuiltins(reg *workflow.Registry, q graph.Querier) {
	workflow.RegisterTyped(reg, BuiltinScope,
		"expand doc-sweep targets via codegraph, scan comments, and provision disjoint worktree lanes",
		func(ctx context.Context, in ScopeIn) (ScopeOut, error) {
			return BuildScope(ctx, q, in)
		})
	workflow.RegisterTyped(reg, BuiltinMergeLanes,
		"gate and merge child doc-sweep worker lanes onto the collector lane via the merge train",
		MergeChildLanes)
	workflow.RegisterTyped(reg, BuiltinReport,
		"filter stale/trivial comments against live codegraph, write [TAG] memory report, and reindex",
		func(ctx context.Context, in ReportIn) (ReportOut, error) {
			return FilterAndWriteReport(ctx, q, in)
		})
	workflow.RegisterTyped(reg, BuiltinFinish,
		"verify zero remaining comment violations and passing build/vet/tests, then optionally land collector lane",
		FinishSweep)
}

// MergeChildLanes enqueues child worker lanes onto the collector branch and runs the merge train.
func MergeChildLanes(ctx context.Context, in MergeLanesIn) (MergeLanesOut, error) {
	if in.EarlyDone || len(in.ChildLanes) == 0 {
		return MergeLanesOut{Passed: true, Summary: "single-lane or dry-run sweep; no child lanes to merge"}, nil
	}
	root := paths.RepoRootOrDir(in.Root)
	target := strings.TrimPrefix(strings.TrimSpace(in.CollectorBranch), "refs/heads/")
	for _, child := range in.ChildLanes {
		if _, err := lane.EnqueueOn(ctx, root, child, target); err != nil {
			return MergeLanesOut{}, fmt.Errorf("enqueue child lane %s: %w", child, err)
		}
	}
	res, err := lane.RunTrain(ctx, lane.TrainOptions{Repo: root, Target: target})
	if err != nil {
		return MergeLanesOut{}, err
	}
	lane.CleanLanded(ctx, root, res.Landed, nil)
	passed := len(res.Ejected) == 0
	summary := fmt.Sprintf("merged %d child lanes (%d ejected) into %s", len(res.Landed), len(res.Ejected), target)
	return MergeLanesOut{Merged: len(res.Landed), Ejected: len(res.Ejected), Passed: passed, Summary: summary}, nil
}

// FinishSweep verifies the collector lane, lands it if asked, and fails with the reason when either step did not pass.
func FinishSweep(ctx context.Context, in FinishIn) (FinishOut, error) {
	if in.EarlyDone {
		return FinishOut{Passed: true, VerifyOK: true, Summary: "dry-run or zero dirty files; nothing to verify"}, nil
	}
	root := paths.RepoRootOrDir(in.Root)
	workDir := cmp.Or(strings.TrimSpace(in.CollectorDir), root)
	checkRep, err := analyze.CheckComments(ctx, analyze.CommentScanOptions{Root: workDir, Paths: in.DirtyFiles})
	if err != nil {
		return FinishOut{}, err
	}
	pkgs := packageDirsFor(in.DirtyFiles)
	verRep, err := analyze.RunVerify(ctx, analyze.VerifyOptions{Root: workDir, Targets: pkgs, Race: true, Short: true})
	if err != nil {
		return FinishOut{}, err
	}
	out := FinishOut{
		RemainingViolations: checkRep.ViolationCount,
		VerifyOK:            verRep.Passed,
		Passed:              checkRep.Passed && verRep.Passed,
		Summary:             formatFinishSummary(checkRep.ViolationCount, verRep),
	}
	if !out.Passed && out.VerifyOK && in.Iteration > 0 && in.Iteration < workflow.DocSweepRounds {
		out.Summary += "; another round follows"
		return out, nil
	}
	if out.Passed && in.Land && strings.TrimSpace(in.CollectorLane) != "" {
		if out, err = landCollectorLane(ctx, root, in, out); err != nil {
			return out, err
		}
	}
	if !out.Passed {
		return out, fmt.Errorf("doc-sweep did not finish: %s", out.Summary)
	}
	return out, nil
}

func landCollectorLane(ctx context.Context, root string, in FinishIn, out FinishOut) (FinishOut, error) {
	target := strings.TrimPrefix(strings.TrimSpace(in.TargetBranch), "refs/heads/")
	if _, err := lane.EnqueueOn(ctx, root, in.CollectorLane, target); err != nil {
		return out, err
	}
	res, err := lane.RunTrain(ctx, lane.TrainOptions{Repo: root, Target: target})
	if err != nil {
		return out, err
	}
	lane.CleanLanded(ctx, root, res.Landed, nil)
	_, _ = lane.Sweep(ctx, root, lane.SweepOptions{})
	for _, r := range res.Landed {
		if string(r.Lane) == in.CollectorLane {
			out.Landed = true
			out.ReceiptRef = gitx.LandedRef(r.Lane)
			out.Summary += "; landed onto " + target
			return out, nil
		}
	}
	out.Passed = false
	out.Summary += "; collector lane ejected"
	return out, nil
}

func packageDirsFor(files []string) []string {
	seen := map[string]bool{}
	for _, f := range files {
		if strings.HasSuffix(strings.ToLower(f), ".go") {
			dir := filepath.ToSlash(filepath.Dir(f))
			if dir == "." {
				seen["."] = true
			} else {
				seen["./"+dir] = true
			}
		}
	}
	if len(seen) == 0 {
		return []string{"./..."}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func formatFinishSummary(remaining int, ver analyze.VerifyReport) string {
	if remaining > 0 {
		return fmt.Sprintf("%d comment violations remain; %s", remaining, ver.Summary)
	}
	return "0 comment violations; " + ver.Summary
}
