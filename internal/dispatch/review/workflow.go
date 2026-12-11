package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/tools/gitx"
	"github.com/edotau/claude-code/internal/workflow"
)

// RunState holds the chained state passed through the review workflow's prepare, parallel, and loop stages.
type RunState struct {
	Config    Config
	Assembled ReviewContext
	PatchID   string
	Shards    []string
	Ledger    Ledger
	Ordinal   int
	Current   subagents.ReviewRound
	Judgments []Judgment
	Stopped   bool
}

// NewWorkflow composes review as a reusable workflow.SubWorkflow: synchronous diff/sharding/ledger preparation
// followed by a LoopOrchestrator whose rounds run reviewers via ParallelOrchestrator.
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
	return st, err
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
		ReviewedPatchID: st.Ledger.PatchID, Findings: []subagents.Finding{},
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
	conc := st.Config.Concurrency
	if conc <= 0 {
		conc = 6
	}
	var emitMu sync.Mutex
	emitSafe := func(ev ReviewEvent) {
		emitMu.Lock()
		emitReviewEvent(st.Config, ev)
		emitMu.Unlock()
	}
	hedged, stop := newHedge(ctx, prompts, st.Config.HedgeGrace)
	defer stop()
	branches := make([]workflow.ParallelBranch[reviewResult], len(prompts))
	for i, prompt := range prompts {
		name := fmt.Sprintf("%s-%s-%s", prompt.Family, prompt.Lens, prompt.Shard)
		branches[i] = workflow.BranchFunc(name, func(_ context.Context, _ reviewResult) (reviewResult, error) {
			return hedged.settle(runOneReviewer(hedged.ctx, st.Config, st.Ledger.Trace.Stage, prompt, emitSafe)), nil
		})
	}
	results, err := dispatchReviewGroups(context.WithoutCancel(ctx), branches, len(st.Shards), conc)
	for _, group := range results {
		for _, result := range group {
			st.Current.Reviewers = append(st.Current.Reviewers, result.judgment.ReviewerRun)
			st.Current.Findings = append(st.Current.Findings, result.findings...)
			st.Judgments = append(st.Judgments, result.judgment)
		}
	}
	return st, err
}

type reviewerGroup struct {
	branches []workflow.ParallelBranch[reviewResult]
	slots    int
}

func dispatchReviewGroups(ctx context.Context, branches []workflow.ParallelBranch[reviewResult], shards, limit int) ([][]reviewResult, error) {
	if len(branches) == 0 {
		return nil, nil
	}
	if len(branches) == shards || len(branches) <= limit {
		group, err := dispatchReviewerGroup(ctx, reviewerGroup{branches, limit})
		return [][]reviewResult{group}, err
	}
	groups := slices.Collect(slices.Chunk(branches, shards))
	jobs := make([]reviewerGroup, len(groups))
	for index, group := range groups {
		slots := limit / len(groups)
		if index < limit%len(groups) {
			slots++
		}
		jobs[index] = reviewerGroup{group, max(1, slots)}
	}
	return parallel.Map(ctx, limit, jobs, dispatchReviewerGroup)
}

func dispatchReviewerGroup(ctx context.Context, group reviewerGroup) ([]reviewResult, error) {
	var out []reviewResult
	par := workflow.NewParallelOrchestrator("review-reviewers", workflow.ParallelConfig[reviewResult]{
		Policy:      workflow.ParallelBestEffort,
		Concurrency: group.slots,
		Merge: func(_ reviewResult, results []workflow.ParallelBranchResult[reviewResult]) (reviewResult, error) {
			out = make([]reviewResult, 0, len(results))
			for _, r := range results {
				if r.Err != nil {
					return reviewResult{}, r.Err
				}
				out = append(out, r.State)
			}
			return reviewResult{}, nil
		},
	}, group.branches...)
	_, err := par.Dispatch(ctx, reviewResult{})
	return out, err
}

// hedge stops waiting for slower reviewers once every shard has a judgment and the grace period has passed.
type hedge struct {
	parent, ctx context.Context
	cancel      context.CancelFunc
	grace       time.Duration
	mu          sync.Mutex
	pending     map[string]bool // shards no reviewer has judged yet
	timer       *time.Timer
}

func newHedge(parent context.Context, prompts []ReviewPrompt, grace time.Duration) (*hedge, func()) {
	if grace <= 0 {
		grace = hedgeGrace
	}
	h := &hedge{parent: parent, grace: grace, pending: make(map[string]bool)}
	h.ctx, h.cancel = context.WithCancel(parent)
	for _, p := range prompts {
		h.pending[p.Shard] = true
	}
	return h, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.timer != nil {
			h.timer.Stop()
		}
		h.cancel()
	}
}

// settle starts the grace timer when the last shard is judged, and marks a reviewer the hedge cut off as hedged.
func (h *hedge) settle(res reviewResult) reviewResult {
	h.mu.Lock()
	defer h.mu.Unlock()
	if res.judgment.Status == status.ReviewerJudged {
		delete(h.pending, res.judgment.Shard)
		if len(h.pending) == 0 && h.timer == nil {
			h.timer = time.AfterFunc(h.grace, h.cancel)
		}
	} else if h.ctx.Err() != nil && h.parent.Err() == nil {
		res.judgment.Status = status.ReviewerHedged
	}
	return res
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
	st.Current.Findings = TriageAndVerifyInRepo(
		ctx, st.Config.Jev, st.Config.Repo, st.Config.Head, st.Current.Findings, "", st.Config.MaxFindings,
	)
	err := withLedgerLock(st.Config.StateDir, st.PatchID, func() error { return st.publishRound(ctx) })
	if err != nil {
		return st, errors.Join(err, ctx.Err())
	}
	if st.Current.Verdict == status.ReviewShip && st.Ordinal == st.Config.Rounds && ctx.Err() == nil {
		if err := st.publishReceiptOutsideLock(ctx); err != nil {
			return st, errors.Join(err, ctx.Err())
		}
	}
	emitReviewEvent(st.Config, ReviewEvent{
		Kind: "round_done", Stage: fmt.Sprintf("round-%d", st.Current.N),
		Verdict: st.Current.Verdict, Findings: len(st.Current.Findings),
	})
	st.Stopped = ctx.Err() != nil || st.Current.Verdict != status.ReviewShip
	return st, nil
}

func (st *RunState) publishReceiptOutsideLock(ctx context.Context) error {
	payload, err := json.Marshal(st.Ledger.Review)
	if err == nil {
		err = writeReceipt(ctx, st.Config.Repo, st.Ledger.PatchID, payload)
	}
	if err == nil {
		return nil
	}
	note := "advisory review receipt not recorded: " + err.Error()
	return withLedgerLock(st.Config.StateDir, st.PatchID, func() error {
		latest, exists, rErr := ReadLedger(st.Config.StateDir, st.PatchID)
		if rErr != nil || !exists {
			return rErr
		}
		latest.Notes = append(latest.Notes, note)
		st.Ledger = latest
		return WriteLedger(st.Config.StateDir, latest)
	})
}

func (st *RunState) publishRound(ctx context.Context) error {
	latest, exists, err := ReadLedger(st.Config.StateDir, st.PatchID)
	if err != nil {
		return err
	}
	if exists {
		if latest.Repo != st.Config.Repo || latest.Bar != st.Config.Bar {
			return errors.New("review ledger: repository or severity bar differs from existing review")
		}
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
	st.Ledger.Rounds = append(st.Ledger.Rounds, st.Current)
	st.Ledger.Judgments = append(st.Ledger.Judgments, st.Judgments...)
	st.Ledger.Updated, st.Ledger.Reviewed = time.Now().UTC(), st.Config.Head
	return WriteLedger(st.Config.StateDir, st.Ledger)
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
		if s.Resolution == status.ResolutionOpen {
			continue
		}
		if s.File == cand.File && nearbyDuplicate(s, cand) {
			return s, true
		}
	}
	return subagents.Finding{}, false
}

// runParallelReviewers bridges unit tests directly onto the ParallelOrchestrator-backed reviewer round step.
func runParallelReviewers(
	ctx context.Context, cfg Config, ledger Ledger, ordinal, n int, contents []string, round *subagents.ReviewRound,
) []Judgment {
	st := RunState{Config: cfg, Ledger: ledger, Ordinal: ordinal, Shards: contents, Current: *round}
	st.Current.N = n
	next, _ := runReviewersParallelStep(ctx, st)
	*round = next.Current
	return next.Judgments
}
