package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/tools/gitx"
	"github.com/edotau/claude-code/internal/workflow"
)

// RunState holds the chained state passed through the review workflow's prepare, parallel, and loop stages.
type RunState struct {
	Advisories []string
	Config     Config
	Assembled  ReviewContext
	PatchID    string
	Shards     []string
	Ledger     Ledger
	Ordinal    int
	Current    subagents.ReviewRound
	Judgments  []Judgment
	Stopped    bool
	CarryNote  string // open findings of the ledger this one supersedes, appended to each reviewer's instructions
}

// NewWorkflow composes review as a reusable workflow.SubWorkflow: synchronous diff/sharding/ledger preparation
// followed by a LoopOrchestrator whose rounds run reviewers concurrently.
func NewWorkflow(cfg Config) *workflow.SubWorkflow[RunState] {
	rounds := newReviewRoundsWorkflow(cfg.Rounds)
	return workflow.NewSubWorkflow("review", workflow.FuncWorkflow("review", func(ctx context.Context, st RunState) (RunState, error) {
		st, err := prepareReviewState(ctx, st)
		if err != nil {
			return st, err
		}
		st, err = rounds.Dispatch(ctx, st)
		return st, errors.Join(err, ctx.Err())
	}))
}

func prepareReviewState(ctx context.Context, st RunState) (RunState, error) {
	if err := ctx.Err(); err != nil {
		return st, err
	}
	cfg, err := prepare(ctx, st.Config)
	st.Config = cfg
	if err != nil {
		return st, err
	}
	if st, err = contextStep(ctx, st); err != nil {
		return st, err
	}
	shards, err := contexts(ctx, st.Config, &st.Assembled)
	if err != nil {
		return st, err
	}
	st.Shards = shards
	ledger, err := openLedger(st.Config, st.PatchID)
	st.Ledger = ledger
	if err != nil {
		return st, err
	}
	return st.withCarry(ctx), nil
}

// contextStep reads base..head once and derives the parsed diffs, the graph context and the patch id from that text.
func contextStep(ctx context.Context, st RunState) (RunState, error) {
	cfg := st.Config
	raw, err := gitx.ReadPatch(ctx, cfg.Repo, cfg.Base, cfg.Head)
	if err != nil {
		return st, fmt.Errorf("review diff: %w", err)
	}
	diffs, err := gitx.ParsePatch(raw)
	if err != nil {
		return st, fmt.Errorf("review diff: %w", err)
	}
	st.Advisories = testAdvisories(diffs)
	seed := ReviewContext{Repo: cfg.Repo, Base: cfg.Base, Head: cfg.Head, Check: cfg.Check}
	if st.Assembled, err = seed.annotate(ctx, cfg.Querier, diffs); err != nil {
		return st, err
	}
	st.PatchID, err = gitx.PatchIDOf(ctx, cfg.Repo, raw)
	return st, err
}

func newReviewRoundsWorkflow(rounds int) *workflow.LoopOrchestrator[RunState] {
	if rounds <= 0 {
		rounds = 1
	}
	hooks := workflow.LoopHooks[RunState]{
		IsDone: func(st RunState) bool { return st.Stopped },
	}
	return workflow.NewLoopOrchestrator("review-rounds", rounds, func(ctx context.Context, st RunState) (RunState, error) {
		st, err := runReviewersParallelStep(ctx, startReviewRound(st))
		if err != nil && ctx.Err() == nil {
			return st, err
		}
		st, publishErr := runJudgeRoundStep(ctx, st)
		return st, errors.Join(err, publishErr)
	}, hooks)
}

func startReviewRound(st RunState) RunState {
	st.Ordinal++
	n := len(st.Ledger.Rounds) + 1
	round := subagents.ReviewRound{
		N: n, Phase: subagents.ReviewOther, ReviewedSHA: st.Config.Head,
		ReviewedPatchID: st.Ledger.PatchID, Findings: []subagents.Finding{}, StartedAt: time.Now().UTC(),
	}
	if st.Config.FinalPhase {
		round.Phase = subagents.ReviewFinal
	}
	if st.Ordinal == 1 && len(st.Config.StaticFindings) > 0 {
		round.Findings = append(round.Findings, qualifyStatic(st.Config.StaticFindings, n, st.Ledger.Trace.Stage)...)
	}
	st.Current = round
	st.Judgments = nil
	return st
}

func runReviewersParallelStep(ctx context.Context, st RunState) (RunState, error) {
	if st.Config.NoLLM {
		st.Current.Reviewers = []subagents.ReviewerRun{{Step: "static", Shard: "all", Status: status.ReviewerJudged}}
		return st, nil
	}
	prompts := buildRoundPrompts(st.Config, st.Ledger, st.Ordinal, st.Current.N, st.Shards)
	if len(prompts) == 0 {
		return st, nil
	}
	for i := range prompts {
		prompts[i].Instructions += st.CarryNote
	}
	if len(prompts) == 1 {
		return runSingleReviewerFast(ctx, st, prompts[0]), nil
	}
	st.Judgments = make([]Judgment, len(prompts))
	findings := dispatchBulkheadReviewers(ctx, st, prompts)
	st.Current.Reviewers = make([]subagents.ReviewerRun, len(prompts))
	for index := range prompts {
		st.Current.Reviewers[index] = st.Judgments[index].ReviewerRun
		st.Current.Findings = append(st.Current.Findings, findings[index]...)
	}
	return st, nil
}

func runSingleReviewerFast(ctx context.Context, st RunState, p ReviewPrompt) RunState {
	emit := noopReviewEmit
	if st.Config.OnEvent != nil {
		emit = func(ev ReviewEvent) { emitReviewEvent(st.Config, ev) }
	}
	res := runPromptWithStageEvents(ctx, st.Config, st.Ledger.Trace.Stage, p, emit)
	st.Current.Reviewers = []subagents.ReviewerRun{res.judgment.ReviewerRun}
	if len(res.findings) > 0 {
		st.Current.Findings = append(st.Current.Findings, res.findings...)
	}
	st.Judgments = []Judgment{res.judgment}
	return st
}

func noopReviewEmit(ReviewEvent) {}

func runPromptWithStageEvents(
	ctx context.Context, cfg Config, stage ids.StageID, p ReviewPrompt, emit func(ReviewEvent),
) reviewResult {
	wfEmit := workflow.EventEmitterFromContext(ctx)
	if wfEmit == nil {
		return runOneReviewer(ctx, cfg, stage, p, emit)
	}
	bName := string(p.Step)
	started := time.Now()
	wfEmit(workflow.StreamEvent{Kind: workflow.EventStageStart, Workflow: "review-reviewers", Stage: bName, At: started.UTC()})
	res := runOneReviewer(ctx, cfg, stage, p, emit)
	workState := status.WorkFailed
	if res.judgment.Status == status.ReviewerJudged {
		workState = status.WorkPassed
	} else if res.canceledByCtx {
		workState = status.WorkCanceled
	}
	wfEmit(workflow.StreamEvent{
		Kind: workflow.EventStageComplete, Workflow: "review-reviewers", Stage: bName,
		Status: workState, Error: res.judgment.Error,
		ElapsedMS: float64(time.Since(started)) / float64(time.Millisecond), At: time.Now().UTC(),
	})
	return res
}

func dispatchBulkheadReviewers(ctx context.Context, st RunState, prompts []ReviewPrompt) [][]subagents.Finding {
	conc := st.Config.Concurrency
	if conc <= 0 {
		conc = 6
	}
	shards := max(1, len(st.Shards))
	reviewers := max(1, len(prompts)/shards)
	workers := min(conc, len(prompts))
	emitSafe := noopReviewEmit
	if st.Config.OnEvent != nil {
		var emitMu sync.Mutex
		emitSafe = func(ev ReviewEvent) {
			emitMu.Lock()
			emitReviewEvent(st.Config, ev)
			emitMu.Unlock()
		}
	}
	hedged, stop := newHedge(ctx, shards, reviewers > 1 && !st.Config.RequireAll && st.Config.Quorum <= 1, st.Config.HedgeGrace)
	defer stop()
	sched := newReviewerScheduler(len(prompts), reviewers, shards, workers)
	findings := make([][]subagents.Finding, len(prompts))
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			runBulkheadWorker(hedged, sched, st.Config, st.Ledger.Trace.Stage, prompts, emitSafe, st.Judgments, findings)
		}()
	}
	wg.Wait()
	return findings
}

func runBulkheadWorker(
	hedged *hedge, sched *reviewerScheduler, cfg Config, stage ids.StageID,
	prompts []ReviewPrompt, emit func(ReviewEvent), judgments []Judgment, findings [][]subagents.Finding,
) {
	for {
		idx, rev, shard, ok := sched.acquire(hedged)
		if !ok {
			return
		}
		var res reviewResult
		if hedged.isTriggered() {
			res = skippedHedgedResult(prompts[idx])
		} else {
			res = hedged.settle(shard, runPromptWithStageEvents(hedged.ctx, cfg, stage, prompts[idx], emit))
		}
		judgments[idx], findings[idx] = res.judgment, res.findings
		sched.release(rev)
	}
}

func skippedHedgedResult(p ReviewPrompt) reviewResult {
	return reviewResult{
		judgment: Judgment{
			Round: p.Round, Family: p.Family, Lens: p.Lens, Verdict: status.ReviewUnjudged,
			ReviewerRun: subagents.ReviewerRun{Step: p.Step, Shard: p.Shard, Status: status.ReviewerHedged},
		},
	}
}

// reviewerScheduler enforces a work-conserving bulkhead across reviewer families while preferring unjudged shards.
type reviewerScheduler struct {
	mu        sync.Mutex
	total     int
	reviewers int
	shards    int
	workers   int
	taken     []bool
	rem       []int
	inFlight  []int
	activeRev int
	turn      int
}

func newReviewerScheduler(total, reviewers, shards, workers int) *reviewerScheduler {
	rem := make([]int, reviewers)
	for r := range reviewers {
		rem[r] = shards
	}
	return &reviewerScheduler{
		total: total, reviewers: reviewers, shards: shards, workers: workers,
		taken: make([]bool, total), rem: rem, inFlight: make([]int, reviewers), activeRev: reviewers,
	}
}

func (s *reviewerScheduler) acquire(h *hedge) (idx, rev, shard int, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeRev == 0 {
		return 0, 0, 0, false
	}
	for offset := range s.reviewers {
		r := (s.turn + offset) % s.reviewers
		if s.rem[r] == 0 {
			continue
		}
		capSlots := s.workers
		if s.workers > 1 && s.activeRev > 1 {
			capSlots = s.workers - 1
		}
		if s.inFlight[r] >= capSlots {
			continue
		}
		sh := s.pickShardLocked(r, h)
		if sh < 0 {
			continue
		}
		s.taken[r*s.shards+sh] = true
		s.rem[r]--
		if s.rem[r] == 0 {
			s.activeRev--
		}
		s.inFlight[r]++
		s.turn = (r + 1) % s.reviewers
		return r*s.shards + sh, r, sh, true
	}
	return 0, 0, 0, false
}

func (s *reviewerScheduler) pickShardLocked(rev int, h *hedge) int {
	base := rev * s.shards
	fallback := -1
	for sh := range s.shards {
		if s.taken[base+sh] {
			continue
		}
		if fallback < 0 {
			fallback = sh
		}
		if h.isShardPending(sh) {
			return sh
		}
	}
	return fallback
}

func (s *reviewerScheduler) release(rev int) {
	s.mu.Lock()
	s.inFlight[rev]--
	s.mu.Unlock()
}

// hedge stops waiting for slower reviewers once every shard has a judgment and the grace period has passed.
type hedge struct {
	parent    context.Context
	ctx       context.Context
	cancel    context.CancelFunc
	enabled   bool
	grace     time.Duration
	judged    []atomic.Bool
	remShards atomic.Int32
	triggered atomic.Bool
	mu        sync.Mutex
	timer     *time.Timer
}

func newHedge(parent context.Context, shards int, enabled bool, grace time.Duration) (*hedge, func()) {
	if !enabled {
		return &hedge{parent: parent, ctx: parent}, func() {}
	}
	if grace <= 0 {
		grace = hedgeGrace
	}
	h := &hedge{
		parent:  parent,
		enabled: true,
		grace:   grace,
		judged:  make([]atomic.Bool, shards),
	}
	h.remShards.Store(int32(shards))
	h.ctx, h.cancel = context.WithCancel(parent)
	return h, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.timer != nil {
			h.timer.Stop()
		}
		h.cancel()
	}
}

func (h *hedge) isShardPending(shard int) bool {
	if !h.enabled || shard < 0 || shard >= len(h.judged) {
		return true
	}
	return !h.judged[shard].Load()
}

func (h *hedge) isTriggered() bool {
	return h.enabled && h.triggered.Load() && h.parent.Err() == nil
}

// settle starts the grace timer when the last shard is judged, and marks only hedge-canceled runs as hedged.
func (h *hedge) settle(shard int, res reviewResult) reviewResult {
	if !h.enabled {
		return res
	}
	if res.judgment.Status == status.ReviewerJudged {
		if shard >= 0 && shard < len(h.judged) && h.judged[shard].CompareAndSwap(false, true) {
			if h.remShards.Add(-1) == 0 {
				h.startTimer()
			}
		}
		return res
	}
	if res.canceledByCtx && h.triggered.Load() && h.parent.Err() == nil {
		res.judgment.Status = status.ReviewerHedged
		res.judgment.Error = ""
	}
	return res
}

func (h *hedge) startTimer() {
	h.mu.Lock()
	if h.timer == nil {
		h.timer = time.AfterFunc(h.grace, func() {
			h.triggered.Store(true)
			h.cancel()
		})
	}
	h.mu.Unlock()
}

func buildRoundPrompts(cfg Config, ledger Ledger, ordinal, n int, shards []string) []ReviewPrompt {
	selected := pick(cfg.AuthorFamily, ordinal, cfg.Families, cfg.Focus)
	prompts := make([]ReviewPrompt, 0, len(selected)*len(shards))
	for _, r := range selected {
		for shard, content := range shards {
			prompts = append(prompts, r.prompt(cfg, n, shard+1, ledger.PatchID, content))
		}
	}
	return prompts
}

func runJudgeRoundStep(ctx context.Context, st RunState) (RunState, error) {
	st.Current.Coverage = shardCoverage(st.Config, st.Judgments)
	st.Current.Advisories = st.Advisories
	st.Current.Findings = triageRound(ctx, st.Config, st.Current.Findings)
	err := withLedgerLock(st.Config.StateDir, st.PatchID, func() error { return st.publishRound(ctx) })
	if err != nil {
		return st, errors.Join(err, ctx.Err())
	}
	if err := st.handOn(); err != nil {
		st.Ledger.Notes = append(st.Ledger.Notes, "earlier ledger not marked superseded: "+err.Error())
	}
	emitReviewEvent(st.Config, ReviewEvent{
		Kind: "round_done", Stage: fmt.Sprintf("round-%d", st.Current.N),
		Verdict: st.Current.Verdict, Findings: len(st.Current.Findings),
	})
	st.Stopped = ctx.Err() != nil || st.Current.Verdict != status.ReviewShip
	return st, nil
}

// triageRound caps and verifies what is still open and keeps every fix, so each reviewer edit stays listed.
func triageRound(ctx context.Context, cfg Config, findings []subagents.Finding) []subagents.Finding {
	var open, fixed []subagents.Finding
	for _, f := range findings {
		if f.Resolution == status.ResolutionFix {
			fixed = append(fixed, f)
		}
	}
	for _, f := range findings {
		if f.Resolution != status.ResolutionFix && !duplicateFinding(fixed, f) {
			open = append(open, f)
		}
	}
	return append(TriageAndVerifyInRepo(ctx, cfg.Jev, cfg.Repo, cfg.Head, open, "", cfg.MaxFindings), Triage(fixed, "", 0)...)
}

func (st *RunState) publishReceiptLocked(ctx context.Context) error {
	payload, err := json.Marshal(st.Ledger.Review)
	if err == nil {
		err = writeReceipt(ctx, st.Config.Repo, st.Ledger.PatchID, payload)
	}
	if err == nil {
		return nil
	}
	st.Ledger.Notes = append(st.Ledger.Notes, "advisory review receipt not recorded: "+err.Error())
	return WriteLedger(st.Config.StateDir, st.Ledger)
}

func (st *RunState) publishRound(ctx context.Context) error {
	latest, exists, err := ReadLedger(st.Config.StateDir, st.PatchID)
	if err != nil {
		return err
	}
	if exists {
		if !sameReviewRepo(latest, st.Config.Repo) || !st.Config.Bar.IsValid() {
			return errors.New("review ledger: repository or severity bar differs from existing review")
		}
		rebarLedger(&latest, st.Config.Bar)
		st.Ledger = latest
	} else if len(st.Ledger.Rounds) != 0 {
		return errors.New("review ledger removed during review")
	}
	st.renumberRoundIfNeeded(len(st.Ledger.Rounds) + 1)
	st.Current.Findings, st.Current.Suppressed = suppressSettledFindings(st.Current.Findings, st.Ledger.Settled)
	st.Current.Verdict = judgeRound(st.Current, st.Config.Bar, settledIDs(st.Ledger.Settled))
	if st.Current.Verdict == status.ReviewShip && priorOpen(st.Ledger) {
		st.Current.Verdict = status.ReviewFixRequired
	}
	if interrupted := ctx.Err(); interrupted != nil {
		st.Ledger.Notes = append(st.Ledger.Notes, fmt.Sprintf("round %d interrupted: %v", st.Current.N, interrupted))
		if st.Current.Verdict == status.ReviewShip {
			st.Current.Verdict = status.ReviewUnjudged
		}
	}
	st.Ledger.Base, st.Ledger.Head, st.Ledger.Cap = st.Config.Base, st.Config.Head, st.Config.Rounds
	if cd := gitCommonDir(st.Config.Repo); cd != "" {
		st.Ledger.CommonDir = cd
	}
	st.Current.Usage = sumReviewerUsage(st.Current.Reviewers)
	st.Current.EndedAt = time.Now().UTC()
	st.Ledger.Rounds = append(st.Ledger.Rounds, st.Current)
	st.Ledger.Usage = sumRoundUsage(st.Ledger.Rounds)
	st.Ledger.Judgments = append(st.Ledger.Judgments, st.Judgments...)
	st.Ledger.Updated, st.Ledger.Reviewed = time.Now().UTC(), st.Config.Head
	if err := WriteLedger(st.Config.StateDir, st.Ledger); err != nil {
		return err
	}
	if CountFixed(st.Current.Findings) > 0 {
		return nil
	}
	if st.Current.Verdict == status.ReviewShip && st.Ordinal == st.Config.Rounds && ctx.Err() == nil {
		return st.publishReceiptLocked(ctx)
	}
	return nil
}

func (st *RunState) renumberRoundIfNeeded(number int) {
	if number == st.Current.N {
		return
	}
	st.Current.N = number
	for index := range st.Judgments {
		st.Judgments[index].Round = number
	}
	for index := range st.Current.Findings {
		finding := &st.Current.Findings[index]
		finding.Key = ids.FindingKey(fmt.Sprintf("round-%d-%s", number, finding.Key))
		finding.ID = ids.FindingID(string(st.Ledger.Trace.Stage) + "#" + string(finding.Key))
	}
}

func suppressSettledFindings(
	findings, settled []subagents.Finding,
) ([]subagents.Finding, []subagents.SuppressedFinding) {
	if len(settled) == 0 || len(findings) == 0 {
		return findings, nil
	}
	kept := make([]subagents.Finding, 0, len(findings))
	var suppressed []subagents.SuppressedFinding
	for _, f := range findings {
		if f.Resolution == status.ResolutionOpen {
			if s, ok := matchSettledFinding(f, settled); ok {
				suppressed = append(suppressed, subagents.SuppressedFinding{Finding: f, Settled: s.ID, Reason: s.Reason})
				continue
			}
		}
		kept = append(kept, f)
	}
	return kept, suppressed
}

func matchSettledFinding(cand subagents.Finding, settled []subagents.Finding) (subagents.Finding, bool) {
	for _, s := range settled {
		if !keepsCode(s.Resolution) || cand.Severity.Rank() > s.Severity.Rank() {
			continue
		}
		if s.File == cand.File && nearbyDuplicate(s, cand) {
			return s, true
		}
	}
	return subagents.Finding{}, false
}

// keepsCode reports a settlement where the owner chose not to change the code; a re-raised fix or escalate stays open.
func keepsCode(r status.Resolution) bool {
	return r == status.ResolutionContest || r == status.ResolutionDropped || r == status.ResolutionTechdebt
}

// sumReviewerUsage totals token usage across all reviewer runs in a single round.
func sumReviewerUsage(runs []subagents.ReviewerRun) meter.Usage {
	var total meter.Usage
	for _, r := range runs {
		total = total.Add(r.Usage)
	}
	return total
}

// sumRoundUsage totals token usage across every persisted review round.
func sumRoundUsage(rounds []subagents.ReviewRound) meter.Usage {
	var total meter.Usage
	for _, rd := range rounds {
		total = total.Add(rd.Usage)
	}
	return total
}

// runParallelReviewers bridges unit tests directly onto the bulkhead-scheduled reviewer round step.
func runParallelReviewers(
	ctx context.Context, cfg Config, ledger Ledger, ordinal, n int, contents []string, round *subagents.ReviewRound,
) []Judgment {
	st := RunState{Config: cfg, Ledger: ledger, Ordinal: ordinal, Shards: contents, Current: *round}
	st.Current.N = n
	next, _ := runReviewersParallelStep(ctx, st)
	*round = next.Current
	return next.Judgments
}
