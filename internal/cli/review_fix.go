package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/lane"
	"github.com/edotau/claude-code/internal/dispatch/review"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/store/statefile"
	"github.com/edotau/claude-code/internal/tools/gitx"
	"github.com/edotau/claude-code/internal/verb"
	"github.com/edotau/claude-code/internal/workflow"
)

const (
	defaultReviewFixLane  = "review-fixes"
	defaultReviewFixLevel = "MEDIUM"
	maxReviewFixRounds    = review.DefaultLoopIterations
)

type reviewFixArgs struct {
	repo         string
	base         string
	head         string
	lane         string
	pool         string
	level        string
	maxFindings  int
	maxIter      int
	syncRun      bool
	dryRun       bool
	loopWorker   bool
	releaseHeld  bool // worker only: the task the held findings waited for has landed, so they join the loop
	checkOverlap bool
	nextFilesCSV string
	format       string
	workdir      string // fix in place in this existing lane worktree: one sync fixer, no lane create, no land
}

type reviewFixReport struct {
	PatchID          string              `json:"patch_id"`
	Level            string              `json:"level,omitempty"`
	MaxFindings      int                 `json:"max_findings,omitempty"`
	Round            int                 `json:"round"`
	MaxRounds        int                 `json:"max_rounds"`
	Lane             string              `json:"lane,omitempty"`
	WorktreeDir      string              `json:"worktree_dir,omitempty"`
	Reused           bool                `json:"reused,omitempty"`
	Async            bool                `json:"async"`
	Started          bool                `json:"started,omitempty"`
	PID              int                 `json:"pid,omitempty"`
	StateFile        string              `json:"state_file,omitempty"`
	DryRun           bool                `json:"dry_run,omitempty"`
	LoopCompleted    bool                `json:"loop_completed,omitempty"`
	CheckOverlap     bool                `json:"check_overlap,omitempty"`
	OverlappingFiles []string            `json:"overlapping_files,omitempty"`
	Held             []subagents.Finding `json:"held,omitempty"`
	Actionable       []subagents.Finding `json:"actionable"`
	DeferredTechdebt []subagents.Finding `json:"deferred_techdebt"`
	Note             string              `json:"note,omitempty"`
}

type reviewAsyncLoopIn struct {
	Repo          string              `json:"repo"`
	PatchID       string              `json:"patch_id"`
	Base          string              `json:"base"`
	Head          string              `json:"head"`
	Lane          string              `json:"lane"`
	Pool          string              `json:"pool"`
	Bar           string              `json:"bar"`
	MaxFindings   int                 `json:"max_findings"`
	MaxIterations int                 `json:"max_iterations"`
	DryRun        bool                `json:"dry_run"`
	CheckOverlap  bool                `json:"check_overlap"`
	NextFiles     workflow.StringList `json:"next_files"`
}

type reviewAsyncLoopOut struct {
	Started       bool   `json:"started"`
	Lane          string `json:"lane"`
	WorktreeDir   string `json:"worktree_dir"`
	Reused        bool   `json:"reused"`
	PID           int    `json:"pid"`
	StateFile     string `json:"state_file"`
	AsyncCount    int    `json:"async_count"`
	HeldCount     int    `json:"held_count,omitempty"`
	LoopCompleted bool   `json:"loop_completed"`
}

func runReviewFix(ctx context.Context, args []string, streams verb.IO) int {
	a := reviewFixArgs{
		lane: defaultReviewFixLane, level: defaultReviewFixLevel, maxFindings: review.DefaultMaxFindings,
		maxIter: maxReviewFixRounds, head: "HEAD", format: "text",
	}
	fs := flag.NewFlagSet("review fix", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&a.repo, "root", "", "checkout root (default: the current checkout)")
	fs.StringVar(&a.base, "base", "", "base commit when <patch-id> is omitted")
	fs.StringVar(&a.head, "head", "HEAD", "head commit when <patch-id> is omitted")
	fs.StringVar(&a.lane, "lane", defaultReviewFixLane, "single worktree lane reused across review fix rounds")
	fs.StringVar(&a.pool, "pool", "", "routing pool for the fix worker dispatch")
	fs.StringVar(&a.level, "bar", defaultReviewFixLevel, "minimum severity to fix (CRITICAL|HIGH+|MEDIUM|LOW|all)")
	fs.IntVar(&a.maxFindings, "max-findings", review.DefaultMaxFindings, "cap on findings queued per sweep (0 = uncapped)")
	fs.IntVar(&a.maxIter, "max-iter", maxReviewFixRounds, "maximum async loop iterations (1..5, default 3)")
	fs.BoolVar(&a.syncRun, "sync", false, "run the fix loop synchronously instead of detached in the background")
	fs.BoolVar(&a.dryRun, "dry-run", false, "prepare/reuse the single review-fix lane without spawning a worker")
	defaultOverlap := statefile.ReadReducers(paths.StateDir()).Has(statefile.ReducerReviewOverlap)
	fs.BoolVar(&a.checkOverlap, "check-overlap", defaultOverlap, "hold findings that overlap --next-files until that task lands (default false; true when review_overlap reducer is enabled)")
	fs.StringVar(&a.nextFilesCSV, "next-files", "", "comma-separated next-task paths checked when --check-overlap is true")
	fs.BoolVar(&a.loopWorker, "loop-worker", false, "internal detached LoopOrchestrator worker mode")
	fs.BoolVar(&a.releaseHeld, "release-held", false, "internal worker mode: take up the findings held for a landed task")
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

func runReviewAsyncLoopBuiltin(ctx context.Context, in reviewAsyncLoopIn) (reviewAsyncLoopOut, error) {
	a := reviewFixArgs{
		repo: in.Repo, base: in.Base, head: cmp.Or(in.Head, "HEAD"),
		lane: cmp.Or(in.Lane, defaultReviewFixLane), pool: in.Pool,
		level:        cmp.Or(strings.TrimSpace(in.Bar), defaultReviewFixLevel),
		maxFindings:  cmp.Or(in.MaxFindings, review.DefaultMaxFindings),
		maxIter:      review.ClampLoopIterations(in.MaxIterations),
		dryRun:       in.DryRun,
		checkOverlap: in.CheckOverlap,
		nextFilesCSV: strings.Join(in.NextFiles, ","),
	}
	rep, err := dispatchReviewFix(ctx, a, strings.TrimSpace(in.PatchID))
	if err != nil {
		return reviewAsyncLoopOut{}, err
	}
	return reviewAsyncLoopOut{
		Started: rep.Started, Lane: rep.Lane, WorktreeDir: rep.WorktreeDir, Reused: rep.Reused,
		PID: rep.PID, StateFile: rep.StateFile, AsyncCount: len(rep.Actionable),
		HeldCount: len(rep.Held), LoopCompleted: rep.LoopCompleted,
	}, nil
}

func autoDispatchAsyncReviewFix(ctx context.Context, a reviewLoopArgs, rev subagents.Review, streams verb.IO) int {
	fixArgs := reviewFixArgs{
		repo: cmp.Or(rev.Repo, a.cfg.Repo), base: cmp.Or(rev.Base, a.cfg.Base),
		head: cmp.Or(rev.Head, a.cfg.Head), lane: cmp.Or(a.fixLane, defaultReviewFixLane),
		pool: a.pool, level: defaultReviewFixLevel, maxFindings: cmp.Or(a.cfg.MaxFindings, review.DefaultMaxFindings),
		maxIter: maxReviewFixRounds, checkOverlap: a.checkOverlap, nextFilesCSV: a.nextFilesCSV,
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
	a.repo = repo
	a.maxIter = review.ClampLoopIterations(a.maxIter)
	a.level = cmp.Or(strings.TrimSpace(a.level), defaultReviewFixLevel)
	bar, err := review.ParseSeverityBar(a.level)
	if err != nil {
		return reviewFixReport{}, err
	}
	if a.loopWorker {
		return runReviewLoopWorker(ctx, a, bar, patchID)
	}
	patchID, ledger, err := resolveFixLedger(ctx, a, patchID)
	if err != nil {
		return reviewFixReport{}, err
	}
	round := len(ledger.Rounds)
	actionable, deferred := partitionFixFindings(ledger, bar, a.maxFindings, round, a.maxIter)
	rep := reviewFixReport{
		PatchID: patchID, Level: a.level, MaxFindings: a.maxFindings, Round: round, MaxRounds: a.maxIter,
		Async: !a.syncRun, DryRun: a.dryRun,
		Actionable: verb.NonNilSlice(actionable), DeferredTechdebt: verb.NonNilSlice(deferred),
	}
	if len(actionable) == 0 {
		rep.LoopCompleted = true
		rep.Note = "no actionable findings; remaining non-blocking items go to memory/techdebt/"
		return rep, nil
	}
	if a.workdir != "" {
		return runInPlaceFix(ctx, a, rep)
	}
	return startOrRunFixLoop(ctx, a, bar, ledger, applyFixOverlapGate(ctx, a, bar, actionable, rep))
}

// applyFixOverlapGate moves findings that touch the next task's files out of this sweep; they run once it lands.
func applyFixOverlapGate(
	ctx context.Context, a reviewFixArgs, bar status.Severity, actionable []subagents.Finding, rep reviewFixReport,
) reviewFixReport {
	nextFiles := verb.SplitCSV(a.nextFilesCSV)
	if !a.checkOverlap || len(nextFiles) == 0 {
		return rep
	}
	split := review.SplitFindingsWithOverlap(ctx, review.OverlapInput{
		Enabled: true, Repo: a.repo, Findings: actionable, Bar: bar, NextFiles: nextFiles, Querier: defaultGraphBackend(),
	})
	rep.CheckOverlap = true
	rep.OverlappingFiles = verb.NonNilSlice(split.OverlappingFiles)
	rep.Held = verb.NonNilSlice(split.Held)
	if len(split.Held) > 0 {
		rep.Actionable = verb.NonNilSlice(withoutFindings(actionable, split.Held))
	}
	return rep
}

// withoutFindings returns all in order, less the findings whose ID is in drop.
func withoutFindings(all, drop []subagents.Finding) []subagents.Finding {
	if len(drop) == 0 {
		return all
	}
	skip := make(map[ids.FindingID]bool, len(drop))
	for _, f := range drop {
		skip[f.ID] = true
	}
	var out []subagents.Finding
	for _, f := range all {
		if !skip[f.ID] {
			out = append(out, f)
		}
	}
	return out
}

func resolveFixLedger(ctx context.Context, a reviewFixArgs, patchID string) (string, review.Ledger, error) {
	if patchID == "" {
		cfg, _, err := review.ResolveDefaults(ctx, a.repo, review.Config{Base: a.base, Head: a.head})
		if err != nil {
			return "", review.Ledger{}, err
		}
		if patchID, err = gitx.PatchID(ctx, a.repo, cfg.Base, cfg.Head); err != nil {
			return "", review.Ledger{}, err
		}
	}
	ledger, ok, err := review.ReadLedger(paths.StateDir(), patchID)
	if err != nil {
		return "", review.Ledger{}, err
	}
	if !ok {
		return "", review.Ledger{}, fmt.Errorf("review ledger not found for patch %s", patchID)
	}
	return patchID, ledger, nil
}

func startOrRunFixLoop(
	ctx context.Context, a reviewFixArgs, bar status.Severity, ledger review.Ledger, rep reviewFixReport,
) (reviewFixReport, error) {
	laneSlug := cmp.Or(strings.TrimSpace(a.lane), defaultReviewFixLane)
	ln, reused, err := lane.Ensure(ctx, lane.CreateOpts{
		Repo: a.repo, Slug: ids.LaneName(laneSlug), Role: subagents.LaneReview, Reuse: true,
	})
	if err != nil {
		return rep, err
	}
	rep.Lane, rep.WorktreeDir, rep.Reused = string(ln.Name), ln.Path, reused
	stateDir := paths.StateDir()
	rep.StateFile = review.LoopStatePath(stateDir, rep.PatchID)
	initial := review.LoopState{
		Schema: 1, PatchID: rep.PatchID, Repo: a.repo, Base: ledger.Base, Head: ledger.Head,
		Lane: rep.Lane, WorktreeDir: rep.WorktreeDir, Level: a.level, MaxFindings: a.maxFindings,
		MaxIterations: a.maxIter, Open: rep.Actionable, Deferred: rep.DeferredTechdebt, Status: "queued",
		Held: rep.Held, HeldFor: verb.SplitCSV(a.nextFilesCSV), Pool: a.pool, Target: ln.Target,
	}
	if len(rep.Held) == 0 {
		initial.HeldFor = nil
	}
	if len(rep.Actionable) == 0 {
		initial.Status = "held"
		rep.Note = "every finding touches the next task's files; they start when that task lands"
	}
	if err := review.WriteLoopState(stateDir, initial); err != nil {
		return rep, err
	}
	if a.dryRun || len(rep.Actionable) == 0 {
		return rep, nil
	}
	if a.syncRun {
		err = fsx.WithFileLock(review.LoopLockPath(stateDir, rep.Lane), func() error {
			rep, err = executeLoopOrchestrator(ctx, a, bar, initial, rep)
			return err
		})
		return rep, err
	}
	pid, err := spawnDetachedLoopWorker(stateDir, a, rep.PatchID, rep.Lane, rep.WorktreeDir)
	if err != nil {
		return rep, err
	}
	rep.Started, rep.PID = true, pid
	return rep, nil
}

// runInPlaceFix dispatches one fixer into an existing lane worktree and waits; the caller commits and lands its edits.
func runInPlaceFix(ctx context.Context, a reviewFixArgs, rep reviewFixReport) (reviewFixReport, error) {
	rep.Lane, rep.WorktreeDir, rep.Reused, rep.Async = a.lane, a.workdir, true, false
	if a.dryRun {
		return rep, nil
	}
	st := review.LoopState{
		Schema: 1, PatchID: rep.PatchID, Repo: a.repo, Lane: a.lane, WorktreeDir: a.workdir, Level: a.level,
		Iteration: rep.Round, MaxIterations: a.maxIter, Open: rep.Actionable,
	}
	if _, err := runSyncFixDispatch(ctx, a.workdir, a.pool, buildLoopStepPrompt(st)); err != nil {
		return rep, err
	}
	rep.Started = true
	return rep, nil
}

// runReviewLoopWorker holds the fix lane's lock for the whole loop: a second loop waits instead of sharing the tree.
func runReviewLoopWorker(ctx context.Context, a reviewFixArgs, bar status.Severity, patchID string) (reviewFixReport, error) {
	var rep reviewFixReport
	lock := review.LoopLockPath(paths.StateDir(), cmp.Or(strings.TrimSpace(a.lane), defaultReviewFixLane))
	err := fsx.WithFileLock(lock, func() error {
		var err error
		rep, err = runLockedLoopWorker(ctx, a, bar, patchID)
		return err
	})
	return rep, err
}

func runLockedLoopWorker(ctx context.Context, a reviewFixArgs, bar status.Severity, patchID string) (reviewFixReport, error) {
	stateDir := paths.StateDir()
	st, ok, err := review.ReadLoopState(stateDir, patchID)
	if err != nil {
		return reviewFixReport{}, err
	}
	if a.releaseHeld && ok && len(st.Held) == 0 {
		return reviewFixReport{PatchID: patchID, LoopCompleted: true, Note: "no held findings left to release"}, nil
	}
	if !ok || a.releaseHeld {
		// The ledger, not the old state, says what is still open: an earlier loop settled what it fixed.
		if st, err = loopStateFromLedger(ctx, a, bar, patchID); err != nil {
			return reviewFixReport{}, err
		}
	}
	rep := reviewFixReport{
		PatchID: st.PatchID, Level: a.level, MaxFindings: a.maxFindings, Lane: st.Lane, WorktreeDir: st.WorktreeDir,
		MaxRounds: a.maxIter, StateFile: review.LoopStatePath(stateDir, st.PatchID),
	}
	return executeLoopOrchestrator(ctx, a, bar, st, rep)
}

func loopStateFromLedger(ctx context.Context, a reviewFixArgs, bar status.Severity, patchID string) (review.LoopState, error) {
	resolvedID, ledger, err := resolveFixLedger(ctx, a, patchID)
	if err != nil {
		return review.LoopState{}, err
	}
	actionable, deferred := partitionFixFindings(ledger, bar, a.maxFindings, len(ledger.Rounds), a.maxIter)
	ln, _, err := lane.Ensure(ctx, lane.CreateOpts{
		Repo: a.repo, Slug: ids.LaneName(cmp.Or(a.lane, defaultReviewFixLane)), Role: subagents.LaneReview, Reuse: true,
	})
	if err != nil {
		return review.LoopState{}, err
	}
	return review.LoopState{
		Schema: 1, PatchID: resolvedID, Repo: a.repo, Base: ledger.Base, Head: ledger.Head,
		Lane: string(ln.Name), WorktreeDir: ln.Path, Level: a.level, MaxFindings: a.maxFindings,
		MaxIterations: a.maxIter, Open: actionable, Deferred: deferred, Pool: a.pool,
	}, nil
}

func executeLoopOrchestrator(
	ctx context.Context, a reviewFixArgs, bar status.Severity, initial review.LoopState, rep reviewFixReport,
) (reviewFixReport, error) {
	orch := review.NewLoopOrchestrator("review-fixer", a.maxIter, paths.StateDir(), makeLoopStepHandler(a.pool, bar, a.maxFindings))
	finalState, err := orch.Dispatch(ctx, initial)
	if err == nil && finalState.Status == "max_iterations" && finalState.ReviewPatchID != "" && len(finalState.FixOpen) == 0 {
		// The round cap filed what was left on the fixes as techdebt (owner, 2026-12-09), so they land without it.
		err = landFixLane(ctx, finalState)
	}
	if len(finalState.Deferred) > 0 {
		err = errors.Join(err, appendDeferredTechdebt(finalState.Repo, finalState))
	}
	rep.Round = finalState.Iteration
	rep.LoopCompleted = finalState.LoopCompleted
	rep.Actionable = verb.NonNilSlice(append(finalState.Open, finalState.FixOpen...))
	rep.DeferredTechdebt = verb.NonNilSlice(finalState.Deferred)
	return rep, err
}

func makeLoopStepHandler(pool string, bar status.Severity, maxFindings int) review.LoopHandler {
	return func(ctx context.Context, st review.LoopState) (review.LoopState, error) {
		ln, _, err := lane.Ensure(ctx, lane.CreateOpts{
			Repo: st.Repo, Slug: ids.LaneName(cmp.Or(st.Lane, defaultReviewFixLane)), Role: subagents.LaneReview, Reuse: true,
		})
		if err != nil {
			return st, err
		}
		st.Lane, st.WorktreeDir = string(ln.Name), ln.Path
		if restack, rErr := lane.Restack(ctx, st.Repo, ln, ln.Target); rErr == nil {
			st.Restacked = append(st.Restacked, restack.Action)
			if restack.AfterOID != "" {
				st.Head = restack.AfterOID
			}
			if restack.Action == "conflict_dropped" && len(restack.ConflictedFiles) > 0 {
				st = pruneSupersededFindings(ctx, st, restack.ConflictedFiles)
				if len(st.Open) == 0 {
					st.LoopCompleted = true
					return st, nil
				}
			}
		}
		if _, err := runSyncFixDispatch(ctx, st.WorktreeDir, pool, buildLoopStepPrompt(st)); err != nil {
			return st, err
		}
		return reviewAndLandFixes(ctx, st, ln, bar, maxFindings)
	}
}

// reviewAndLandFixes commits the fixer's edits and reviews the lane's whole diff; only a SHIP lands it, and
// findings on the fixes themselves become the next round's work instead of reaching the target unreviewed.
func reviewAndLandFixes(
	ctx context.Context, st review.LoopState, ln subagents.Lane, bar status.Severity, maxFindings int,
) (review.LoopState, error) {
	msg := fmt.Sprintf("fix(review): %.12s round %d", st.PatchID, st.Iteration)
	if _, err := lane.Commit(ctx, ln.Path, msg); err != nil && !errors.Is(err, lane.ErrNothingToCommit) {
		return st, err
	}
	base, err := gitx.MergeBase(ctx, st.Repo, ln.Target, ln.Branch)
	if err != nil {
		return st, err
	}
	head, err := gitx.RevParse(ctx, st.Repo, "refs/heads/"+ln.Branch+"^{commit}")
	if err != nil {
		return st, err
	}
	st.Head, st.LastCommit = head, head
	// Set only once the review, and on SHIP the landing, went through: an error leaves the pending work in the state.
	patchID, fixOpen := "", []subagents.Finding(nil)
	if head != base {
		if patchID, fixOpen, err = reviewFixLane(ctx, st, ln, base, head, bar, maxFindings); err != nil {
			return st, err
		}
	}
	st.ReviewPatchID, st.FixOpen = patchID, fixOpen
	// The patch's own findings stay in Open beside the fix review's, so the round cap decides on both.
	st.Open = openLoopFindings(st, bar, maxFindings)
	st.LoopCompleted = len(st.Open)+len(st.FixOpen) == 0
	return st, nil
}

// reviewLaneOnce reviews base..head in the lane's tree and commits what the reviewer fixed there.
func reviewLaneOnce(
	ctx context.Context, st review.LoopState, ln subagents.Lane, base, head string, bar status.Severity,
) (subagents.ReviewRound, bool, error) {
	last := subagents.ReviewRound{Verdict: status.ReviewUnjudged}
	rev, err := execReviewLoop(ctx, review.Config{Repo: ln.Path, Base: base, Head: head, Rounds: 1, Bar: bar}, 0)
	if err != nil {
		return last, false, err
	}
	if n := len(rev.Rounds); n > 0 {
		last = rev.Rounds[n-1]
	}
	edited, err := commitReviewerEdits(ctx, ln.Path, fmt.Sprintf("fix(review): %.12s reviewer fixes", st.PatchID), "")
	return last, edited, err
}

// commitReviewerEdits commits what reviewers fixed in a lane's own tree, and reports whether there was anything.
func commitReviewerEdits(ctx context.Context, dir, subject, trailer string) (bool, error) {
	_, err := lane.Commit(ctx, dir, subject+"\n\n"+trailer)
	if errors.Is(err, lane.ErrNothingToCommit) {
		return false, nil
	}
	return err == nil, err
}

// reviewFixLane reviews the lane's unlanded diff from the lane's own tree (the static pre-pass reads files on
// disk, and the main checkout's are stale). SHIP lands it; FIX REQUIRED returns that review's patch id and findings.
func reviewFixLane(
	ctx context.Context, st review.LoopState, ln subagents.Lane, base, head string, bar status.Severity, maxFindings int,
) (string, []subagents.Finding, error) {
	last, edited, err := reviewLaneOnce(ctx, st, ln, base, head, bar)
	if err == nil && edited && last.Verdict == status.ReviewShip {
		last, _, err = reviewLaneOnce(ctx, st, ln, base, ln.Branch, bar)
	}
	if err != nil {
		return "", nil, fmt.Errorf("review of the fixes in %s: %w", ln.Path, err)
	}
	switch last.Verdict {
	case status.ReviewShip:
		return "", nil, landFixLane(ctx, st)
	case status.ReviewFixRequired:
		// Taken from the review itself: a ledger that cannot be read must not look like a clean review.
		open := review.FilterFindingsForLevel(last.Findings, bar, maxFindings)
		if len(open) == 0 {
			return "", nil, fmt.Errorf("review of the fixes asked for changes but listed none; they stay unlanded in %s", ln.Path)
		}
		return last.ReviewedPatchID, open, nil
	default:
		return "", nil, fmt.Errorf("review of the fixes was not judged; they stay unlanded in %s", ln.Path)
	}
}

// openLoopFindings reads what the loop's patch still has open, less the findings held for a task that has not
// landed; a ledger that cannot be read leaves Open as it was.
func openLoopFindings(st review.LoopState, bar status.Severity, maxFindings int) []subagents.Finding {
	ledger, ok, err := review.ReadLedger(paths.StateDir(), st.PatchID)
	if err != nil || !ok {
		return st.Open
	}
	// Round 0 keeps every finding actionable; the loop's own cap files the non-blocking rest as techdebt.
	open, _ := partitionFixFindings(ledger, bar, maxFindings, 0, st.MaxIterations)
	return withoutFindings(open, st.Held)
}

// landFixLane lands the fix lane's reviewed commits on its target through the train.
func landFixLane(ctx context.Context, st review.LoopState) error {
	ln, _, ok, err := lane.Load(ctx, st.Repo, ids.LaneName(st.Lane))
	if err != nil || !ok {
		return errors.Join(err, fmt.Errorf("review fix lane %q not found", st.Lane))
	}
	d, err := lane.Deliver(ctx, lane.DeliverOpts{Repo: st.Repo, Lane: ln, Message: "fix(review): " + st.PatchID[:12]})
	if err != nil || !d.Landed {
		return errors.Join(err, fmt.Errorf("review fixes not landed (%s); they stay in %s", d.Reason, ln.Path))
	}
	return nil
}

// releaseHeldFixes starts the fix loop for findings that waited on a task whose files a land just delivered
// (before..after on the target); it reports and never fails the land (R40).
func releaseHeldFixes(ctx context.Context, repo, before, after string, w io.Writer) {
	if after == "" || after == before {
		return
	}
	stateDir := paths.StateDir()
	held := review.HeldLoopStates(stateDir, repo)
	if len(held) == 0 {
		return
	}
	landed, err := gitx.DiffNames(ctx, repo, before, after)
	if err != nil {
		fmt.Fprintf(w, "review fix: held findings not released: %v\n", err)
		return
	}
	for _, st := range held {
		// Only a land on the branch the fixes go to ends the hold; the same files reaching another branch do not.
		tip, err := gitx.RevParse(ctx, repo, "refs/heads/"+st.Target+"^{commit}")
		if err != nil || tip != after || !review.TouchesAny(st.HeldFor, landed) {
			continue
		}
		a := reviewFixArgs{
			repo: st.Repo, lane: st.Lane, pool: st.Pool, level: cmp.Or(st.Level, defaultReviewFixLevel), maxFindings: st.MaxFindings,
			maxIter: review.ClampLoopIterations(st.MaxIterations), releaseHeld: true,
		}
		pid, err := spawnDetachedLoopWorker(stateDir, a, st.PatchID, st.Lane, st.WorktreeDir)
		if err != nil {
			fmt.Fprintf(w, "review fix %s: held findings not released: %v\n", st.PatchID, err)
			continue
		}
		fmt.Fprintf(w, "review fix %s: %d held findings released (pid %d)\n", st.PatchID, len(st.Held), pid)
	}
}

// pruneSupersededFindings defers non-blocking findings on files rewritten by main when static checks no longer fire.
func pruneSupersededFindings(ctx context.Context, st review.LoopState, conflicted []string) review.LoopState {
	staticSet := activeStaticFiles(ctx, st.WorktreeDir, conflicted)
	var keep []subagents.Finding
	for _, f := range st.Open {
		rel := filepath.ToSlash(f.File)
		if !slices.Contains(conflicted, rel) || review.IsBlockingFinding(f) {
			keep = append(keep, f)
			continue
		}
		if _, err := os.Stat(filepath.Join(st.WorktreeDir, filepath.FromSlash(rel))); err != nil || !staticSet[rel] {
			st.Deferred = append(st.Deferred, f)
			continue
		}
		keep = append(keep, f)
	}
	st.Open = keep
	return st
}

func activeStaticFiles(ctx context.Context, workdir string, files []string) map[string]bool {
	out := map[string]bool{}
	found, err := review.SimplifyFindings(ctx, workdir, files)
	if err != nil {
		return out
	}
	for _, f := range found {
		out[filepath.ToSlash(f.File)] = true
	}
	return out
}

func spawnDetachedLoopWorker(stateDir string, a reviewFixArgs, patchID, lane, workdir string) (int, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, fmt.Errorf("resolve executable: %w", err)
	}
	logPath := filepath.Join(stateDir, "reviews", patchID+"-review.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return 0, err
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 0, err
	}
	argv := []string{
		"review", "fix", patchID, "--loop-worker", "--root", a.repo, "--lane", lane,
		"--bar", a.level, "--max-findings", strconv.Itoa(a.maxFindings),
		"--max-iter", strconv.Itoa(a.maxIter), "--format", "json",
	}
	if strings.TrimSpace(a.pool) != "" {
		argv = append(argv, "--pool", strings.TrimSpace(a.pool))
	}
	if a.releaseHeld {
		argv = append(argv, "--release-held")
	}
	cmd := exec.Command(exe, argv...)
	cmd.Dir = workdir
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return 0, fmt.Errorf("start async review loop: %w", err)
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	_ = logFile.Close()
	return pid, nil
}

func partitionFixFindings(
	ledger review.Ledger, bar status.Severity, maxFindings, round, maxIter int,
) (actionable, deferred []subagents.Finding) {
	if len(ledger.Rounds) == 0 || ledger.SupersededBy != "" {
		return nil, nil // a superseded ledger's open findings were handed to the review of the newer head
	}
	settled := map[string]bool{}
	for _, f := range ledger.Settled {
		settled[string(f.ID)] = true
		settled[string(f.Key)] = true
	}
	last := ledger.Rounds[len(ledger.Rounds)-1]
	var open []subagents.Finding
	for _, f := range last.Findings {
		if !review.IsOpenFinding(f) || settled[string(f.ID)] || settled[string(f.Key)] {
			continue
		}
		open = append(open, f)
	}
	for _, f := range review.FilterFindingsForLevel(open, bar, maxFindings) {
		if round >= maxIter && !review.IsBlockingFinding(f) {
			deferred = append(deferred, f)
			continue
		}
		actionable = append(actionable, f)
	}
	return actionable, deferred
}

// buildLoopStepPrompt briefs one fixer; committing, reviewing and landing its edits stay with the caller.
func buildLoopStepPrompt(st review.LoopState) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Fix open review findings (%s) for patch %s (iteration %d/%d) inside the single reused worktree %s.\n",
		cmp.Or(st.Level, defaultReviewFixLevel), st.PatchID, st.Iteration, st.MaxIterations, st.WorktreeDir)
	b.WriteString("Do NOT create a new worktree; work in this lane.\n")
	writeFindingsBrief(&b, "Findings", st.PatchID, st.Open)
	writeFindingsBrief(&b, "Findings a review raised on the fixes already committed in this lane", st.ReviewPatchID, st.FixOpen)
	b.WriteString("Verify with go build ./..., go vet ./... and claude-code graph check before settling.\n" +
		"Leave your edits uncommitted: the caller commits them in this lane and reviews again. " +
		"Do not commit, land or remove the lane.\n")
	return b.String()
}

// writeFindingsBrief lists one ledger's findings with the settle call that names that ledger's patch id.
func writeFindingsBrief(b *strings.Builder, title, patchID string, findings []subagents.Finding) {
	if len(findings) == 0 {
		return
	}
	fmt.Fprintf(b, "%s:\n", title)
	for _, f := range findings {
		fmt.Fprintf(b, "- [%s] %s (%s:%d): %s\n", f.Severity, f.ID, f.File, f.Line, f.Claim)
	}
	fmt.Fprintf(b, "Settle every one you fix in one call: claude-code review settle %s <id>... --resolution fix "+
		"--reason <why>.\n", patchID)
}

func runSyncFixDispatch(ctx context.Context, workdir, pool, prompt string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve executable: %w", err)
	}
	argv := []string{"agents", "dispatch", "--workdir", workdir, "--format", "json"}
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

// appendDeferredTechdebt writes to the main checkout: memory/ is untracked, so a note in a lane would be lost.
func appendDeferredTechdebt(repo string, st review.LoopState) error {
	dir := filepath.Join(repo, "memory", "techdebt")
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return nil
	}
	path := filepath.Join(dir, "review-deferred.md")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	fmt.Fprintf(f, "\n## Deferred from patch %s (%s)\n\n", st.PatchID, time.Now().UTC().Format("2006-01-02"))
	for _, item := range st.Deferred {
		fmt.Fprintf(f, "- [%s] `%s:%d`: %s\n", item.Severity, item.File, item.Line, item.Claim)
	}
	return nil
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
	fmt.Fprintf(streams.Out, "review fix %s (%s, round %d/%d, %s): %s lane %s (%s)  actionable=%d  deferred=%d",
		rep.PatchID, cmp.Or(rep.Level, defaultReviewFixLevel), rep.Round, rep.MaxRounds, mode, laneAction,
		rep.Lane, rep.WorktreeDir, len(rep.Actionable), len(rep.DeferredTechdebt))
	if rep.PID > 0 {
		fmt.Fprintf(streams.Out, "  pid=%d", rep.PID)
	}
	fmt.Fprintln(streams.Out)
	return verb.ExitOK
}
