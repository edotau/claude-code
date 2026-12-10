package review

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/gitx"
	"github.com/edotau/claude-code/internal/workflow"
)

// RunState holds the chained state passed through the review workflow's sequential, parallel, and loop stages.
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

// ReviewerRoleConfig maps a review model/agent family onto a workflow.RoleConfig with roster and runner options.
func ReviewerRoleConfig(
	roster subagents.Roster, pool *route.PoolTopology, family string, overlay route.Overlay,
) workflow.RoleConfig {
	agentType := familyToAgentType(family)
	cfg := workflow.ResolveRoleConfig(roster, pool, agentType, "", route.Overlay{}, overlay)
	cfg.ReadOnly = true
	return cfg
}

func familyToAgentType(family string) string {
	switch strings.ToLower(strings.TrimSpace(family)) {
	case "gpt", "openai", "codex":
		return workflow.AgentTypeCodex
	case "gemini", "google":
		return workflow.AgentTypeGemini
	case "copilot", "github":
		return workflow.AgentTypeCopilot
	case "opencode":
		return workflow.AgentTypeOpencode
	default:
		return workflow.AgentTypeClaude
	}
}

// NewWorkflow composes review as a reusable workflow.SubWorkflow: an in-process SequentialOrchestrator for
// setup/diff/sharding/ledger, followed by a LoopOrchestrator whose rounds run reviewers via ParallelOrchestrator.
func NewWorkflow(cfg Config) *workflow.SubWorkflow[RunState] {
	prep := newReviewPrepareWorkflow()
	rounds := newReviewRoundsWorkflow(cfg.Rounds)
	return workflow.NewSequentialSubWorkflow("review",
		workflow.StepWorkflow[RunState](prep),
		workflow.StepWorkflow[RunState](rounds),
	)
}

func newReviewPrepareWorkflow() *workflow.SequentialOrchestrator[RunState] {
	return workflow.NewSequentialOrchestrator("review-prepare",
		workflow.StepFunc("prepare", func(ctx context.Context, st RunState) (RunState, error) {
			cfg, err := prepare(ctx, st.Config)
			st.Config = cfg
			return st, err
		}),
		workflow.StepFunc("context", contextStep),
		workflow.StepFunc("shards", func(ctx context.Context, st RunState) (RunState, error) {
			shards, err := contexts(ctx, st.Config, st.Assembled)
			if err != nil {
				return st, err
			}
			st.Shards = shards
			return st, nil
		}),
		workflow.StepFunc("ledger", func(_ context.Context, st RunState) (RunState, error) {
			ledger, err := openLedger(st.Config, st.PatchID)
			st.Ledger = ledger
			return st, err
		}),
	)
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
	roundBody := workflow.NewSequentialOrchestrator("review-round",
		workflow.StepFunc("static", runStaticRoundStep),
		workflow.StepFunc("reviewers", runReviewersParallelStep),
		workflow.StepFunc("judge", runJudgeRoundStep),
	)
	hooks := workflow.LoopHooks[RunState]{
		IsDone: func(st RunState) bool { return st.Stopped },
	}
	return workflow.NewLoopWorkflow("review-rounds", rounds, roundBody, hooks)
}

func runStaticRoundStep(_ context.Context, st RunState) (RunState, error) {
	st.Ordinal++
	n := len(st.Ledger.Rounds) + 1
	round := subagents.ReviewRound{
		N: n, Phase: subagents.ReviewOther, ReviewedSHA: st.Config.Head,
		ReviewedPatchID: st.Ledger.PatchID, Findings: []subagents.Finding{},
	}
	if st.Config.FinalPhase {
		round.Phase = subagents.ReviewFinal
	}
	if len(st.Config.StaticFindings) > 0 {
		round.Findings = append(round.Findings, qualifyStatic(st.Config.StaticFindings, n, st.Ledger.Trace.Stage)...)
	}
	st.Current = round
	st.Judgments = nil
	return st, nil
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
		p := prompt
		name := fmt.Sprintf("%s-%s-%s", p.Family, p.Lens, p.Shard)
		branches[i] = workflow.BranchFunc(name, func(_ context.Context, _ reviewResult) (reviewResult, error) {
			return hedged.settle(runOneReviewer(hedged.ctx, st.Config, st.Ledger.Trace.Stage, p, emitSafe)), nil
		})
	}
	par := workflow.NewParallelOrchestrator("review-reviewers", workflow.ParallelConfig[reviewResult]{
		Policy:      workflow.ParallelBestEffort,
		Concurrency: conc,
		Merge: func(_ reviewResult, results []workflow.ParallelBranchResult[reviewResult]) (reviewResult, error) {
			for _, r := range results {
				st.Current.Reviewers = append(st.Current.Reviewers, r.State.judgment.ReviewerRun)
				st.Current.Findings = append(st.Current.Findings, r.State.findings...)
				st.Judgments = append(st.Judgments, r.State.judgment)
			}
			return reviewResult{}, nil
		},
	}, branches...)
	_, _ = par.Dispatch(context.WithoutCancel(ctx), reviewResult{})
	return st, nil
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
	st.Current.Verdict = judge(st.Current, st.Config.Bar)
	if st.Current.Verdict == status.ReviewShip && priorOpen(st.Ledger) {
		st.Current.Verdict = status.ReviewFixRequired
	}
	emitReviewEvent(st.Config, ReviewEvent{
		Kind: "round_done", Stage: fmt.Sprintf("round-%d", st.Current.N),
		Verdict: st.Current.Verdict, Findings: len(st.Current.Findings),
	})
	st.Ledger.Rounds = append(st.Ledger.Rounds, st.Current)
	st.Ledger.Judgments = append(st.Ledger.Judgments, st.Judgments...)
	st.Ledger.Updated = time.Now().UTC()
	st.Ledger.Reviewed = st.Config.Head
	if st.Current.Verdict == status.ReviewShip && st.Ordinal == st.Config.Rounds && ctx.Err() == nil {
		recordReceipt(ctx, st.Config, &st.Ledger)
	}
	if err := WriteLedger(st.Config.StateDir, st.Ledger); err != nil {
		return st, errors.Join(err, ctx.Err())
	}
	if ctx.Err() != nil {
		st.Stopped = true
		return st, ctx.Err()
	}
	if st.Current.Verdict != status.ReviewShip {
		st.Stopped = true
	}
	return st, nil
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
