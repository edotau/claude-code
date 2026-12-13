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
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/store/statefile"
	"github.com/edotau/claude-code/internal/tools/gitx"
	"github.com/edotau/claude-code/internal/verb"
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
	PromotedInline   []subagents.Finding `json:"promoted_inline,omitempty"`
	Actionable       []subagents.Finding `json:"actionable"`
	DeferredTechdebt []subagents.Finding `json:"deferred_techdebt"`
	Note             string              `json:"note,omitempty"`
}

type reviewAsyncLoopIn struct {
	Repo          string     `json:"repo"`
	PatchID       string     `json:"patch_id"`
	Base          string     `json:"base"`
	Head          string     `json:"head"`
	Lane          string     `json:"lane"`
	Pool          string     `json:"pool"`
	Level         string     `json:"level"`
	MaxFindings   int        `json:"max_findings"`
	MaxIterations int        `json:"max_iterations"`
	DryRun        bool       `json:"dry_run"`
	CheckOverlap  bool       `json:"check_overlap"`
	NextFiles     stringList `json:"next_files"`
}

type reviewAsyncLoopOut struct {
	Started       bool   `json:"started"`
	Lane          string `json:"lane"`
	WorktreeDir   string `json:"worktree_dir"`
	Reused        bool   `json:"reused"`
	PID           int    `json:"pid"`
	StateFile     string `json:"state_file"`
	AsyncCount    int    `json:"async_count"`
	PromotedCount int    `json:"promoted_count,omitempty"`
	LoopCompleted bool   `json:"loop_completed"`
}

func runReviewFix(ctx context.Context, args []string, streams verb.IO) int {
	a := reviewFixArgs{
		lane: defaultReviewFixLane, level: defaultReviewFixLevel, maxFindings: review.DefaultMaxFindings,
		maxIter: maxReviewFixRounds, head: "HEAD", format: "text",
	}
	fs := flag.NewFlagSet("review fix", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&a.repo, "repo", "", "repository (default: the current checkout)")
	fs.StringVar(&a.base, "base", "", "base commit when <patch-id> is omitted")
	fs.StringVar(&a.head, "head", "HEAD", "head commit when <patch-id> is omitted")
	fs.StringVar(&a.lane, "lane", defaultReviewFixLane, "single worktree lane reused across review fix rounds")
	fs.StringVar(&a.pool, "pool", "", "routing pool for the fix worker dispatch")
	fs.StringVar(&a.level, "level", defaultReviewFixLevel, "minimum severity to fix (CRITICAL|HIGH+|MEDIUM|LOW|all)")
	fs.IntVar(&a.maxFindings, "max-findings", review.DefaultMaxFindings, "cap on findings queued per sweep (0 = uncapped)")
	fs.IntVar(&a.maxIter, "max-iter", maxReviewFixRounds, "maximum async loop iterations (1..5, default 3)")
	fs.BoolVar(&a.syncRun, "sync", false, "run the fix loop synchronously instead of detached in the background")
	fs.BoolVar(&a.dryRun, "dry-run", false, "prepare/reuse the single review-fix lane without spawning a worker")
	defaultOverlap := statefile.ReadReducers(paths.StateDir()).Has(statefile.ReducerReviewOverlap)
	fs.BoolVar(&a.checkOverlap, "check-overlap", defaultOverlap, "promote overlapping --next-files findings inline via codegraph (default false; true when review_overlap reducer is enabled)")
	fs.StringVar(&a.nextFilesCSV, "next-files", "", "comma-separated next-task paths checked when --check-overlap is true")
	fs.BoolVar(&a.loopWorker, "loop-worker", false, "internal detached LoopOrchestrator worker mode")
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
		level:        cmp.Or(strings.TrimSpace(in.Level), defaultReviewFixLevel),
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
		PromotedCount: len(rep.PromotedInline), LoopCompleted: rep.LoopCompleted,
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
	bar, err := review.ParseSeverityBar("", a.level)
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
	var split review.OverlapSplit
	rep, split = applyFixOverlapGate(ctx, a, bar, actionable, rep)
	return startOrRunFixLoop(ctx, a, bar, ledger, rep, split)
}

func applyFixOverlapGate(
	ctx context.Context, a reviewFixArgs, bar status.Severity, actionable []subagents.Finding, rep reviewFixReport,
) (reviewFixReport, review.OverlapSplit) {
	nextFiles := verb.SplitCSV(a.nextFilesCSV)
	if !a.checkOverlap || len(nextFiles) == 0 {
		return rep, review.OverlapSplit{}
	}
	split := review.SplitFindingsWithOverlap(ctx, review.OverlapInput{
		Enabled: true, Repo: a.repo, Findings: actionable, Bar: bar, NextFiles: nextFiles, Querier: defaultGraphBackend(),
	})
	rep.CheckOverlap = true
	rep.OverlappingFiles = verb.NonNilSlice(split.OverlappingFiles)
	rep.PromotedInline = verb.NonNilSlice(split.Promoted)
	if len(split.Promoted) > 0 {
		rep.Actionable = verb.NonNilSlice(split.Async)
	}
	return rep, split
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
	ctx context.Context, a reviewFixArgs, bar status.Severity, ledger review.Ledger, rep reviewFixReport, split review.OverlapSplit,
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
	if !a.dryRun && !a.syncRun && len(split.Promoted) > 0 {
		if rep, err = runPromotedOverlapPass(ctx, a, bar, ledger, rep, split); err != nil || len(rep.Actionable) == 0 {
			return rep, err
		}
	}
	initial := review.LoopState{
		Schema: 1, PatchID: rep.PatchID, Repo: a.repo, Base: ledger.Base, Head: ledger.Head,
		Lane: rep.Lane, WorktreeDir: rep.WorktreeDir, Level: a.level, MaxFindings: a.maxFindings,
		MaxIterations: a.maxIter, Open: rep.Actionable, Deferred: rep.DeferredTechdebt, Status: "queued",
	}
	if err := review.WriteLoopState(stateDir, initial); err != nil {
		return rep, err
	}
	if a.dryRun {
		return rep, nil
	}
	if a.syncRun {
		return executeLoopOrchestrator(ctx, a, bar, initial, rep)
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
	if _, err := runSyncFixDispatch(ctx, a.workdir, a.pool, buildLoopStepPrompt(st, false)); err != nil {
		return rep, err
	}
	rep.Started = true
	return rep, nil
}

func runPromotedOverlapPass(
	ctx context.Context, a reviewFixArgs, bar status.Severity, ledger review.Ledger, rep reviewFixReport, split review.OverlapSplit,
) (reviewFixReport, error) {
	inlineArgs := a
	inlineArgs.syncRun, inlineArgs.maxIter = true, 1
	inlineState := review.LoopState{
		Schema: 1, PatchID: rep.PatchID, Repo: a.repo, Base: ledger.Base, Head: ledger.Head,
		Lane: rep.Lane, WorktreeDir: rep.WorktreeDir, Level: a.level, MaxFindings: a.maxFindings,
		MaxIterations: 1, Open: split.Blocking, Deferred: rep.DeferredTechdebt, Status: "queued",
	}
	after, err := executeLoopOrchestrator(ctx, inlineArgs, bar, inlineState, rep)
	if err != nil {
		return after, err
	}
	after.Actionable = verb.NonNilSlice(split.Async)
	after.LoopCompleted = len(split.Async) == 0 && after.LoopCompleted
	return after, nil
}

func runReviewLoopWorker(ctx context.Context, a reviewFixArgs, bar status.Severity, patchID string) (reviewFixReport, error) {
	stateDir := paths.StateDir()
	st, ok, err := review.ReadLoopState(stateDir, patchID)
	if err != nil {
		return reviewFixReport{}, err
	}
	if !ok {
		resolvedID, ledger, lErr := resolveFixLedger(ctx, a, patchID)
		if lErr != nil {
			return reviewFixReport{}, lErr
		}
		actionable, deferred := partitionFixFindings(ledger, bar, a.maxFindings, len(ledger.Rounds), a.maxIter)
		ln, _, eErr := lane.Ensure(ctx, lane.CreateOpts{
			Repo: a.repo, Slug: ids.LaneName(cmp.Or(a.lane, defaultReviewFixLane)), Role: subagents.LaneReview, Reuse: true,
		})
		if eErr != nil {
			return reviewFixReport{}, eErr
		}
		st = review.LoopState{
			Schema: 1, PatchID: resolvedID, Repo: a.repo, Base: ledger.Base, Head: ledger.Head,
			Lane: string(ln.Name), WorktreeDir: ln.Path, Level: a.level, MaxFindings: a.maxFindings,
			MaxIterations: a.maxIter, Open: actionable, Deferred: deferred,
		}
	}
	rep := reviewFixReport{
		PatchID: st.PatchID, Level: a.level, MaxFindings: a.maxFindings, Lane: st.Lane, WorktreeDir: st.WorktreeDir,
		MaxRounds: a.maxIter, StateFile: review.LoopStatePath(stateDir, st.PatchID),
	}
	return executeLoopOrchestrator(ctx, a, bar, st, rep)
}

func executeLoopOrchestrator(
	ctx context.Context, a reviewFixArgs, bar status.Severity, initial review.LoopState, rep reviewFixReport,
) (reviewFixReport, error) {
	orch := review.NewLoopOrchestrator("review-fixer", a.maxIter, paths.StateDir(), makeLoopStepHandler(a.pool, bar, a.maxFindings))
	finalState, err := orch.Dispatch(ctx, initial)
	if len(finalState.Deferred) > 0 {
		_ = appendDeferredTechdebt(finalState.Repo, finalState)
	}
	rep.Round = finalState.Iteration
	rep.LoopCompleted = finalState.LoopCompleted
	rep.Actionable = verb.NonNilSlice(finalState.Open)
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
		if _, err := runSyncFixDispatch(ctx, st.WorktreeDir, pool, buildLoopStepPrompt(st, true)); err != nil {
			return st, err
		}
		if head, hErr := gitx.RevParse(ctx, st.WorktreeDir, "HEAD"); hErr == nil {
			st.Head = head
		}
		if ledger, ok, lErr := review.ReadLedger(paths.StateDir(), st.PatchID); lErr == nil && ok {
			st.Open, _ = partitionFixFindings(ledger, bar, maxFindings, st.Iteration, st.MaxIterations)
		}
		st.LoopCompleted = len(st.Open) == 0
		return st, nil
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
		"review", "fix", patchID, "--loop-worker", "--repo", a.repo, "--lane", lane,
		"--level", a.level, "--max-findings", strconv.Itoa(a.maxFindings),
		"--max-iter", strconv.Itoa(a.maxIter), "--format", "json",
	}
	if strings.TrimSpace(a.pool) != "" {
		argv = append(argv, "--pool", strings.TrimSpace(a.pool))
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
	if len(ledger.Rounds) == 0 {
		return nil, nil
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

// buildLoopStepPrompt briefs one fixer; land=false leaves committing and landing to the caller (plan run's collector).
func buildLoopStepPrompt(st review.LoopState, land bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Fix open review findings (%s) for patch %s (iteration %d/%d) inside the single reused worktree %s.\n",
		cmp.Or(st.Level, defaultReviewFixLevel), st.PatchID, st.Iteration, st.MaxIterations, st.WorktreeDir)
	b.WriteString("Do NOT create a new worktree; work in this lane.\nFindings:\n")
	for _, f := range st.Open {
		fmt.Fprintf(&b, "- [%s] %s (%s:%d): %s\n", f.Severity, f.ID, f.File, f.Line, f.Claim)
	}
	fmt.Fprintf(&b, "Verify with go build ./..., go vet ./... and claude-code graph check, then settle every fixed "+
		"finding in one call with claude-code review settle %s <id>... --resolution fix --reason <why>.\n", st.PatchID)
	if !land {
		b.WriteString("Leave your edits uncommitted: the caller commits them in this lane and reviews again. " +
			"Do not commit, land or remove the lane.\n")
		return b.String()
	}
	fmt.Fprintf(&b, "Then run claude-code worktree land %s -m <message>: it commits the lane, gates go build ./... "+
		"and go vet ./..., and lands.\n", st.Lane)
	return b.String()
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
