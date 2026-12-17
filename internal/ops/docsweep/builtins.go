package docsweep

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/dispatch/lane"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/analyze"
	"github.com/edotau/claude-code/internal/tools/gitx"
	"github.com/edotau/claude-code/internal/workflow"
)

const (
	BuiltinScope  = "docsweep.scope"
	BuiltinCommit = "docsweep.commit"
	BuiltinReport = "docsweep.report"
	BuiltinFinish = "docsweep.finish"
)

// RegisterBuiltins binds the typed doc-sweep workflow builtins onto reg.
func RegisterBuiltins(reg *workflow.Registry, q graph.Querier) {
	workflow.RegisterTyped(reg, BuiltinScope,
		"expand doc-sweep targets via codegraph, scan comments, and slice them onto one collector lane",
		func(ctx context.Context, in ScopeIn) (ScopeOut, error) {
			return BuildScope(ctx, q, in)
		})
	workflow.RegisterTyped(reg, BuiltinCommit,
		"commit every doc-sweep worker's edits on the collector lane once per round",
		CommitSweep)
	workflow.RegisterTyped(reg, BuiltinReport,
		"filter stale/trivial comments against live codegraph, write [TAG] memory report, and reindex",
		func(ctx context.Context, in ReportIn) (ReportOut, error) {
			return FilterAndWriteReport(ctx, q, in)
		})
	workflow.RegisterTyped(reg, BuiltinFinish,
		"verify zero remaining comment violations and passing build/vet/tests, then optionally land collector lane",
		FinishSweep)
}

// CommitSweep stages the round's changed dirty and worker-edited files by name and commits them in one commit.
func CommitSweep(ctx context.Context, in CommitIn) (CommitOut, error) {
	dir := strings.TrimSpace(in.CollectorDir)
	if in.EarlyDone || dir == "" {
		return CommitOut{Passed: true, Summary: "dry-run or zero dirty files; nothing to commit"}, nil
	}
	changed, err := changedSweepFiles(ctx, dir, append(slices.Clone(in.DirtyFiles), workerEditedFiles(in.WorkerItems)...))
	if err != nil {
		return CommitOut{}, err
	}
	if len(changed) == 0 {
		return CommitOut{Passed: true, Summary: "workers changed no files"}, nil
	}
	if _, err := proc.Run(ctx, proc.Spec{Dir: dir, Name: "git", Args: append([]string{"add", "--"}, changed...)}); err != nil {
		return CommitOut{}, fmt.Errorf("stage sweep edits: %w", err)
	}
	msg := fmt.Sprintf("docs: doc-sweep %s round %d", in.Slug, max(in.Iteration, 1))
	oid, err := gitx.Commit(ctx, dir, msg)
	if err != nil {
		return CommitOut{}, fmt.Errorf("commit sweep edits: %w", err)
	}
	summary := fmt.Sprintf("committed %d files as %s", len(changed), oid)
	return CommitOut{Files: len(changed), CommitOID: oid, Passed: true, Summary: summary}, nil
}

// changedSweepFiles keeps the candidates git status lists as changed in dir, sorted and unique.
func changedSweepFiles(ctx context.Context, dir string, candidates []string) ([]string, error) {
	records, err := gitx.StatusPorcelain(ctx, dir)
	if err != nil {
		return nil, fmt.Errorf("read sweep status: %w", err)
	}
	status := make(map[string]bool, len(records))
	for _, rec := range records {
		if len(rec) > 3 {
			status[filepath.ToSlash(rec[3:])] = true
		}
	}
	var out []string
	for _, f := range candidates {
		if f = filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(f), "./")); status[f] && !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	sort.Strings(out)
	return out, nil
}

// workerEditedFiles reads each worker hand-back's edited_files.
func workerEditedFiles(items []any) []string {
	var out []string
	for _, item := range items {
		raw, err := json.Marshal(item)
		if err != nil {
			continue
		}
		var hb struct {
			EditedFiles []string `json:"edited_files"`
		}
		if json.Unmarshal(raw, &hb) == nil {
			out = append(out, hb.EditedFiles...)
		}
	}
	return out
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
