package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/lane/manager"
	"github.com/edotau/claude-code/internal/flow/review/diff"
	"github.com/edotau/claude-code/internal/flow/review/loop"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/verb"
)

const (
	defaultReviewFixLane = "review-fixes"
	maxReviewFixRounds   = 3
)

type reviewFixArgs struct {
	repo    string
	base    string
	head    string
	lane    string
	pool    string
	syncRun bool
	dryRun  bool
	format  string
}

type reviewFixReport struct {
	PatchID          string              `json:"patch_id"`
	Round            int                 `json:"round"`
	MaxRounds        int                 `json:"max_rounds"`
	Lane             string              `json:"lane,omitempty"`
	WorktreeDir      string              `json:"worktree_dir,omitempty"`
	Reused           bool                `json:"reused,omitempty"`
	Async            bool                `json:"async"`
	DryRun           bool                `json:"dry_run,omitempty"`
	DispatchID       string              `json:"dispatch_id,omitempty"`
	Actionable       []subagents.Finding `json:"actionable"`
	DeferredTechdebt []subagents.Finding `json:"deferred_techdebt"`
	Note             string              `json:"note,omitempty"`
}

func runReviewFix(ctx context.Context, args []string, streams verb.IO) int {
	var a reviewFixArgs
	fs := flag.NewFlagSet("review fix", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&a.repo, "repo", "", "repository (default: the current checkout)")
	fs.StringVar(&a.base, "base", "", "base commit when <patch-id> is omitted")
	fs.StringVar(&a.head, "head", "HEAD", "head commit when <patch-id> is omitted")
	fs.StringVar(&a.lane, "lane", defaultReviewFixLane, "single worktree lane reused across review fix rounds 2..3")
	fs.StringVar(&a.pool, "pool", "", "routing pool for the fix worker dispatch")
	fs.BoolVar(&a.syncRun, "sync", false, "wait for fixes instead of dispatching asynchronously in the background")
	fs.BoolVar(&a.dryRun, "dry-run", false, "prepare/reuse the single review-fix lane without spawning a worker")
	fs.StringVar(&a.format, "format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "[<patch-id>]"))
	if code != -1 {
		return code
	}
	if len(pos) > 1 || (a.format != "text" && a.format != "json") {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, "[<patch-id>]"))
		return verb.ExitUsage
	}
	patchID := ""
	if len(pos) == 1 {
		patchID = strings.TrimSpace(pos[0])
	}
	rep, err := dispatchReviewFix(ctx, a, patchID)
	if err != nil {
		return verb.FailRuntime(streams, "review fix", err)
	}
	return writeReviewFixReport(streams, a.format, rep)
}

func autoDispatchAsyncReviewFix(ctx context.Context, a reviewLoopArgs, review subagents.Review, streams verb.IO) int {
	fixArgs := reviewFixArgs{
		repo: cmp.Or(review.Repo, a.cfg.Repo),
		base: cmp.Or(review.Base, a.cfg.Base),
		head: cmp.Or(review.Head, a.cfg.Head),
		lane: cmp.Or(a.fixLane, defaultReviewFixLane),
		pool: a.pool,
	}
	rep, err := dispatchReviewFix(ctx, fixArgs, "")
	if err != nil {
		return verb.FailRuntime(streams, "review --async-fix", err)
	}
	return writeReviewFixReport(streams, a.format, rep)
}

func dispatchReviewFix(ctx context.Context, a reviewFixArgs, patchID string) (reviewFixReport, error) {
	repo, err := planRepoRoot(a.repo)
	if err != nil {
		return reviewFixReport{}, err
	}
	if patchID == "" {
		cfg, _, err := loop.ResolveDefaults(ctx, repo, loop.Config{Base: a.base, Head: a.head})
		if err != nil {
			return reviewFixReport{}, err
		}
		if patchID, err = diff.PatchID(ctx, repo, cfg.Base, cfg.Head); err != nil {
			return reviewFixReport{}, err
		}
	}
	ledger, ok, err := loop.ReadLedger(paths.StateDir(), patchID)
	if err != nil {
		return reviewFixReport{}, err
	}
	if !ok {
		return reviewFixReport{}, fmt.Errorf("review ledger not found for patch %s", patchID)
	}
	round := len(ledger.Rounds)
	actionable, deferred := partitionFixFindings(ledger, round)
	rep := reviewFixReport{
		PatchID: patchID, Round: round, MaxRounds: maxReviewFixRounds, Async: !a.syncRun, DryRun: a.dryRun,
		Actionable: verb.NonNilSlice(actionable), DeferredTechdebt: verb.NonNilSlice(deferred),
	}
	if len(actionable) == 0 {
		rep.Note = "no actionable findings; remaining non-critical items past round 3 go to memory/techdebt/"
		return rep, nil
	}
	laneSlug := cmp.Or(strings.TrimSpace(a.lane), defaultReviewFixLane)
	lane, reused, err := manager.Ensure(ctx, manager.CreateOpts{
		Repo: repo, Slug: ids.LaneName(laneSlug), Role: subagents.LaneReview, Reuse: true,
	})
	if err != nil {
		return rep, err
	}
	rep.Lane, rep.WorktreeDir, rep.Reused = string(lane.Name), lane.Path, reused
	if a.dryRun {
		return rep, nil
	}
	id, err := launchFixDispatch(ctx, lane.Path, a.pool, !a.syncRun, buildReviewFixPrompt(rep))
	if err != nil {
		return rep, err
	}
	rep.DispatchID = id
	return rep, nil
}

func partitionFixFindings(ledger loop.Ledger, round int) (actionable, deferred []subagents.Finding) {
	if len(ledger.Rounds) == 0 {
		return nil, nil
	}
	settled := map[string]bool{}
	for _, f := range ledger.Settled {
		settled[string(f.ID)] = true
		settled[string(f.Key)] = true
	}
	last := ledger.Rounds[len(ledger.Rounds)-1]
	for _, f := range last.Findings {
		if !loop.IsOpenFinding(f) || !f.Severity.AtLeast(ledger.Bar) {
			continue
		}
		if settled[string(f.ID)] || settled[string(f.Key)] {
			continue
		}
		if round >= maxReviewFixRounds && f.Severity != status.SeverityCritical {
			deferred = append(deferred, f)
			continue
		}
		actionable = append(actionable, f)
	}
	return actionable, deferred
}

func buildReviewFixPrompt(rep reviewFixReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Fix open review findings for patch %s (round %d/%d) inside the single reused worktree %s.\n",
		rep.PatchID, rep.Round, rep.MaxRounds, rep.WorktreeDir)
	b.WriteString("Do NOT create a new worktree; commit in this lane and land when verified.\nFindings:\n")
	for _, f := range rep.Actionable {
		fmt.Fprintf(&b, "- [%s] %s (%s:%d): %s\n", f.Severity, f.ID, f.File, f.Line, f.Claim)
	}
	fmt.Fprintf(&b, "Verify with go build ./... && go vet ./... && claude-code graph check, settle via "+
		"claude-code review settle %s <id> --resolution fix --reason <why>, commit with claude-code worktree commit %s, "+
		"and land with claude-code worktree land %s.\n", rep.PatchID, rep.Lane, rep.Lane)
	return b.String()
}

func launchFixDispatch(ctx context.Context, workdir, pool string, async bool, prompt string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve executable: %w", err)
	}
	argv := []string{"agents", "dispatch", "--workdir", workdir, "--format", "json"}
	if async {
		argv = append(argv, "--background")
	}
	if strings.TrimSpace(pool) != "" {
		argv = append(argv, "--pool", strings.TrimSpace(pool))
	}
	argv = append(argv, "--", prompt)
	cmd := exec.CommandContext(ctx, exe, argv...)
	cmd.Dir = workdir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("dispatch review fix: %w: %s", err, strings.TrimSpace(string(out)))
	}
	var parsed struct {
		ID         string `json:"id"`
		DispatchID string `json:"dispatch_id"`
	}
	_ = json.Unmarshal(out, &parsed)
	return cmp.Or(parsed.DispatchID, parsed.ID), nil
}

func writeReviewFixReport(streams verb.IO, format string, rep reviewFixReport) int {
	if format == "json" {
		return verb.WriteJSONExit(streams, rep)
	}
	if rep.Note != "" {
		fmt.Fprintf(streams.Out, "review fix %s (round %d/%d): %s (deferred=%d)\n",
			rep.PatchID, rep.Round, rep.MaxRounds, rep.Note, len(rep.DeferredTechdebt))
		return verb.ExitOK
	}
	mode := "async"
	if !rep.Async {
		mode = "sync"
	}
	laneAction := "created"
	if rep.Reused {
		laneAction = "reused"
	}
	fmt.Fprintf(streams.Out, "review fix %s (round %d/%d, %s): %s lane %s (%s)  actionable=%d  deferred=%d",
		rep.PatchID, rep.Round, rep.MaxRounds, mode, laneAction, rep.Lane, rep.WorktreeDir,
		len(rep.Actionable), len(rep.DeferredTechdebt))
	if rep.DispatchID != "" {
		fmt.Fprintf(streams.Out, "  dispatch=%s", rep.DispatchID)
	}
	fmt.Fprintln(streams.Out)
	return verb.ExitOK
}
