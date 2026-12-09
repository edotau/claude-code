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
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/lane/gitx"
	"github.com/edotau/claude-code/internal/flow/lane/manager"
	"github.com/edotau/claude-code/internal/flow/review/diff"
	"github.com/edotau/claude-code/internal/flow/review/loop"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/verb"
)

const (
	defaultReviewFixLane = "review-fixes"
	maxReviewFixRounds   = loop.DefaultLoopIterations
)

type reviewFixArgs struct {
	repo       string
	base       string
	head       string
	lane       string
	pool       string
	maxIter    int
	syncRun    bool
	dryRun     bool
	loopWorker bool
	format     string
}

type reviewFixReport struct {
	PatchID          string              `json:"patch_id"`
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
	Actionable       []subagents.Finding `json:"actionable"`
	DeferredTechdebt []subagents.Finding `json:"deferred_techdebt"`
	Note             string              `json:"note,omitempty"`
}

type reviewAsyncLoopIn struct {
	Repo          string `json:"repo"`
	PatchID       string `json:"patch_id"`
	Base          string `json:"base"`
	Head          string `json:"head"`
	Lane          string `json:"lane"`
	Pool          string `json:"pool"`
	MaxIterations int    `json:"max_iterations"`
	DryRun        bool   `json:"dry_run"`
}

type reviewAsyncLoopOut struct {
	Started       bool   `json:"started"`
	Lane          string `json:"lane"`
	WorktreeDir   string `json:"worktree_dir"`
	Reused        bool   `json:"reused"`
	PID           int    `json:"pid"`
	StateFile     string `json:"state_file"`
	AsyncCount    int    `json:"async_count"`
	LoopCompleted bool   `json:"loop_completed"`
}

func runReviewFix(ctx context.Context, args []string, streams verb.IO) int {
	a := reviewFixArgs{lane: defaultReviewFixLane, maxIter: maxReviewFixRounds, head: "HEAD", format: "text"}
	fs := flag.NewFlagSet("review fix", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&a.repo, "repo", "", "repository (default: the current checkout)")
	fs.StringVar(&a.base, "base", "", "base commit when <patch-id> is omitted")
	fs.StringVar(&a.head, "head", "HEAD", "head commit when <patch-id> is omitted")
	fs.StringVar(&a.lane, "lane", defaultReviewFixLane, "single worktree lane reused across review fix rounds 2..3")
	fs.StringVar(&a.pool, "pool", "", "routing pool for the fix worker dispatch")
	fs.IntVar(&a.maxIter, "max-iter", maxReviewFixRounds, "maximum async loop iterations (default 3)")
	fs.BoolVar(&a.syncRun, "sync", false, "run the fix loop synchronously instead of detached in the background")
	fs.BoolVar(&a.dryRun, "dry-run", false, "prepare/reuse the single review-fix lane without spawning a worker")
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
		maxIter: cmp.Or(in.MaxIterations, maxReviewFixRounds), dryRun: in.DryRun,
	}
	rep, err := dispatchReviewFix(ctx, a, strings.TrimSpace(in.PatchID))
	if err != nil {
		return reviewAsyncLoopOut{}, err
	}
	return reviewAsyncLoopOut{
		Started: rep.Started, Lane: rep.Lane, WorktreeDir: rep.WorktreeDir, Reused: rep.Reused,
		PID: rep.PID, StateFile: rep.StateFile, AsyncCount: len(rep.Actionable), LoopCompleted: rep.LoopCompleted,
	}, nil
}

func autoDispatchAsyncReviewFix(ctx context.Context, a reviewLoopArgs, review subagents.Review, streams verb.IO) int {
	fixArgs := reviewFixArgs{
		repo: cmp.Or(review.Repo, a.cfg.Repo), base: cmp.Or(review.Base, a.cfg.Base),
		head: cmp.Or(review.Head, a.cfg.Head), lane: cmp.Or(a.fixLane, defaultReviewFixLane),
		pool: a.pool, maxIter: maxReviewFixRounds,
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
	if a.maxIter <= 0 {
		a.maxIter = maxReviewFixRounds
	}
	if a.loopWorker {
		return runReviewLoopWorker(ctx, a, patchID)
	}
	patchID, ledger, err := resolveFixLedger(ctx, a, patchID)
	if err != nil {
		return reviewFixReport{}, err
	}
	round := len(ledger.Rounds)
	actionable, deferred := partitionFixFindings(ledger, round, a.maxIter)
	rep := reviewFixReport{
		PatchID: patchID, Round: round, MaxRounds: a.maxIter, Async: !a.syncRun, DryRun: a.dryRun,
		Actionable: verb.NonNilSlice(actionable), DeferredTechdebt: verb.NonNilSlice(deferred),
	}
	if len(actionable) == 0 {
		rep.LoopCompleted = true
		rep.Note = "no actionable findings; remaining non-blocking items go to memory/techdebt/"
		return rep, nil
	}
	return startOrRunFixLoop(ctx, a, ledger, rep)
}

func resolveFixLedger(ctx context.Context, a reviewFixArgs, patchID string) (string, loop.Ledger, error) {
	if patchID == "" {
		cfg, _, err := loop.ResolveDefaults(ctx, a.repo, loop.Config{Base: a.base, Head: a.head})
		if err != nil {
			return "", loop.Ledger{}, err
		}
		if patchID, err = diff.PatchID(ctx, a.repo, cfg.Base, cfg.Head); err != nil {
			return "", loop.Ledger{}, err
		}
	}
	ledger, ok, err := loop.ReadLedger(paths.StateDir(), patchID)
	if err != nil {
		return "", loop.Ledger{}, err
	}
	if !ok {
		return "", loop.Ledger{}, fmt.Errorf("review ledger not found for patch %s", patchID)
	}
	return patchID, ledger, nil
}

func startOrRunFixLoop(
	ctx context.Context, a reviewFixArgs, ledger loop.Ledger, rep reviewFixReport,
) (reviewFixReport, error) {
	laneSlug := cmp.Or(strings.TrimSpace(a.lane), defaultReviewFixLane)
	lane, reused, err := manager.Ensure(ctx, manager.CreateOpts{
		Repo: a.repo, Slug: ids.LaneName(laneSlug), Role: subagents.LaneReview, Reuse: true,
	})
	if err != nil {
		return rep, err
	}
	rep.Lane, rep.WorktreeDir, rep.Reused = string(lane.Name), lane.Path, reused
	stateDir := paths.StateDir()
	rep.StateFile = loop.LoopStatePath(stateDir, rep.PatchID)
	initial := loop.LoopState{
		Schema: 1, PatchID: rep.PatchID, Repo: a.repo, Base: ledger.Base, Head: ledger.Head,
		Lane: rep.Lane, WorktreeDir: rep.WorktreeDir, MaxIterations: a.maxIter,
		Open: rep.Actionable, Deferred: rep.DeferredTechdebt, Status: "queued",
	}
	if err := loop.WriteLoopState(stateDir, initial); err != nil {
		return rep, err
	}
	if a.dryRun {
		return rep, nil
	}
	if a.syncRun {
		return executeLoopOrchestrator(ctx, a, initial, rep)
	}
	pid, err := spawnDetachedLoopWorker(stateDir, a, rep.PatchID, rep.Lane, rep.WorktreeDir)
	if err != nil {
		return rep, err
	}
	rep.Started, rep.PID = true, pid
	return rep, nil
}

func runReviewLoopWorker(ctx context.Context, a reviewFixArgs, patchID string) (reviewFixReport, error) {
	stateDir := paths.StateDir()
	st, ok, err := loop.ReadLoopState(stateDir, patchID)
	if err != nil {
		return reviewFixReport{}, err
	}
	if !ok {
		resolvedID, ledger, lErr := resolveFixLedger(ctx, a, patchID)
		if lErr != nil {
			return reviewFixReport{}, lErr
		}
		actionable, deferred := partitionFixFindings(ledger, len(ledger.Rounds), a.maxIter)
		lane, _, eErr := manager.Ensure(ctx, manager.CreateOpts{
			Repo: a.repo, Slug: ids.LaneName(cmp.Or(a.lane, defaultReviewFixLane)), Role: subagents.LaneReview, Reuse: true,
		})
		if eErr != nil {
			return reviewFixReport{}, eErr
		}
		st = loop.LoopState{
			Schema: 1, PatchID: resolvedID, Repo: a.repo, Base: ledger.Base, Head: ledger.Head,
			Lane: string(lane.Name), WorktreeDir: lane.Path, MaxIterations: a.maxIter,
			Open: actionable, Deferred: deferred,
		}
	}
	rep := reviewFixReport{
		PatchID: st.PatchID, Lane: st.Lane, WorktreeDir: st.WorktreeDir, MaxRounds: a.maxIter,
		StateFile: loop.LoopStatePath(stateDir, st.PatchID),
	}
	return executeLoopOrchestrator(ctx, a, st, rep)
}

func executeLoopOrchestrator(
	ctx context.Context, a reviewFixArgs, initial loop.LoopState, rep reviewFixReport,
) (reviewFixReport, error) {
	orch := loop.NewLoopOrchestrator("review-fixer", a.maxIter, paths.StateDir(), makeLoopStepHandler(a.pool))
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

func makeLoopStepHandler(pool string) loop.LoopHandler {
	return func(ctx context.Context, st loop.LoopState) (loop.LoopState, error) {
		lane, _, err := manager.Ensure(ctx, manager.CreateOpts{
			Repo: st.Repo, Slug: ids.LaneName(cmp.Or(st.Lane, defaultReviewFixLane)), Role: subagents.LaneReview, Reuse: true,
		})
		if err != nil {
			return st, err
		}
		st.Lane, st.WorktreeDir = string(lane.Name), lane.Path
		if _, err := runSyncFixDispatch(ctx, st.WorktreeDir, pool, buildLoopStepPrompt(st)); err != nil {
			return st, err
		}
		if head, hErr := gitx.RevParse(ctx, st.WorktreeDir, "HEAD"); hErr == nil {
			st.Head = head
		}
		if ledger, ok, lErr := loop.ReadLedger(paths.StateDir(), st.PatchID); lErr == nil && ok {
			remaining, _ := partitionFixFindings(ledger, st.Iteration, st.MaxIterations)
			st.Open = remaining
		}
		st.LoopCompleted = len(st.Open) == 0
		return st, nil
	}
}

func spawnDetachedLoopWorker(stateDir string, a reviewFixArgs, patchID, lane, workdir string) (int, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, fmt.Errorf("resolve executable: %w", err)
	}
	logPath := filepath.Join(stateDir, "reviews", patchID+"-loop.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return 0, err
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 0, err
	}
	argv := []string{
		"review", "fix", patchID, "--loop-worker", "--repo", a.repo,
		"--lane", lane, "--max-iter", strconv.Itoa(a.maxIter), "--format", "json",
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

func partitionFixFindings(ledger loop.Ledger, round, maxIter int) (actionable, deferred []subagents.Finding) {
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
		if round >= maxIter && !loop.IsBlockingFinding(f) {
			deferred = append(deferred, f)
			continue
		}
		actionable = append(actionable, f)
	}
	return actionable, deferred
}

func buildLoopStepPrompt(st loop.LoopState) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Fix open review findings for patch %s (iteration %d/%d) inside the single reused worktree %s.\n",
		st.PatchID, st.Iteration, st.MaxIterations, st.WorktreeDir)
	b.WriteString("Do NOT create a new worktree; commit in this lane and land when verified.\nFindings:\n")
	for _, f := range st.Open {
		fmt.Fprintf(&b, "- [%s] %s (%s:%d): %s\n", f.Severity, f.ID, f.File, f.Line, f.Claim)
	}
	fmt.Fprintf(&b, "Verify with go build ./... && go vet ./... && claude-code graph check, settle via "+
		"claude-code review settle %s <id> --resolution fix --reason <why>, commit with claude-code worktree commit %s, "+
		"and land with claude-code worktree land %s.\n", st.PatchID, st.Lane, st.Lane)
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

func appendDeferredTechdebt(repo string, st loop.LoopState) error {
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
	fmt.Fprintf(streams.Out, "review fix %s (round %d/%d, %s): %s lane %s (%s)  actionable=%d  deferred=%d",
		rep.PatchID, rep.Round, rep.MaxRounds, mode, laneAction, rep.Lane, rep.WorktreeDir,
		len(rep.Actionable), len(rep.DeferredTechdebt))
	if rep.PID > 0 {
		fmt.Fprintf(streams.Out, "  pid=%d", rep.PID)
	}
	fmt.Fprintln(streams.Out)
	return verb.ExitOK
}
