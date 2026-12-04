package loop

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agent/pipeline"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
)

// Stage ids, skills and builtin names of the review loop's pipeline, as the plan's schema names them.
const (
	stageSimplify   = "simplify"
	stageReview     = "review"
	stageFix        = "fix"
	stageRecheck    = "recheck"
	stageLand       = "land"
	stageLandTest   = "land-test"
	skillReview     = "evaluate-code"
	skillFix        = "review-fix"
	builtinSimplify = "review.simplify"
	builtinRecheck  = "review.recheck"
	builtinLand     = "train.land"
)

// pipeline is the loop as typed stages: simplify, a read-only review fan-out repaired by the one fixer, recheck, land.
func (d *reviewLoop) pipeline(ctx context.Context) pipeline.Pipeline {
	fixer := []agentconfig.Overlay{{Agent: d.fixer}}
	review := pipeline.Stage{ID: stageReview, Skill: skillReview, ReadOnly: true, FanOut: reviewerDispatches(ctx, reviewerList(d))}
	if d.o.Fix && d.o.Phase != phaseFinal { // a report and the final round only review: no fix pass follows
		review.OnFail = &pipeline.RepairLoop{MaxRounds: d.o.Rounds, Repair: pipeline.Stage{ID: stageFix, Skill: skillFix, Routes: fixer}}
	}
	stages := []pipeline.Stage{review, {ID: stageRecheck, Builtin: builtinRecheck}, {ID: stageLand, Builtin: builtinLand}}
	if simplifiesIn(d.o, 1) {
		stages = append([]pipeline.Stage{{ID: stageSimplify, Builtin: builtinSimplify, Routes: fixer}}, stages...)
	}
	return pipeline.Pipeline{ID: "review-loop", Lane: filepath.Base(d.root), BaseRef: d.o.Base, Stages: stages}
}

// reviewerDispatches is one dispatch per reviewer: its picked route, then its ordered fallback routes.
func reviewerDispatches(ctx context.Context, rs []Reviewer) []pipeline.Dispatch {
	out := make([]pipeline.Dispatch, len(rs))
	seen := map[string]bool{}
	for i, r := range rs {
		id := r.Agent
		if seen[id] { // a second hop of one agent takes the ledger's "<agent>+<n>" id
			id += "+" + strconv.Itoa(i+1)
		}
		seen[r.Agent] = true
		routes := []agentconfig.Overlay{{Agent: r.Agent, Model: r.Model}}
		for _, fb := range reviewFallbacks(ctx, r) {
			routes = append(routes, agentconfig.Overlay{Agent: fb.Agent, Model: fb.Model})
		}
		out[i] = pipeline.Dispatch{ID: id, Routes: routes}
	}
	return out
}

// stageRunner binds the pipeline's builtins to the loop's steps; the round outcome decides the review stage.
func (d *reviewLoop) stageRunner() pipeline.Runner {
	return pipeline.Runner{
		Skill: d.fixStageRun, // review-fix is the pipeline's one single-dispatch skill stage
		Builtins: map[string]pipeline.BuiltinHandler{builtinSimplify: d.simplifyStageRun,
			builtinRecheck: d.recheckStageRun, builtinLand: d.landStageRun},
		Batches:   map[string]pipeline.BatchHandler{skillReview: d.reviewStageRun},
		Aggregate: func(pipeline.Stage, []pipeline.DispatchResult) pipeline.StageOutcome { return d.roundOutcome },
	}
}

// timed saves a stage's wall time in the ledger; a stage that ends before round 1 opens the ledger waits for it.
func (d *reviewLoop) timed(stage string, round int, start time.Time) {
	d.saveStage(stageTime{Stage: stage, Round: round, Ms: time.Since(start).Milliseconds()})
}

func (d *reviewLoop) saveStage(t stageTime) {
	d.stageTimes = append(d.stageTimes, t)
	if d.st.ID == "" {
		return
	}
	st, err := updateReview(d.st.ID, func(s *reviewFile) error {
		s.Stages = append(s.Stages, d.stageTimes...)
		return nil
	})
	if err != nil {
		loopLogf("stage times: %v", err)
		return
	}
	d.st.Stages, d.stageTimes = st.Stages, nil
}

func (d *reviewLoop) simplifyStageRun(ctx context.Context, _ pipeline.ExecRequest) (pipeline.StageOutcome, error) {
	defer d.timed(stageSimplify, 0, time.Now())
	if err := d.simplifyFirst(ctx); err != nil {
		return pipeline.StageOutcome{Status: pipeline.StatusFailed, StopReason: err.Error()}, err
	}
	return pipeline.StageOutcome{Status: pipeline.StatusPassed}, nil
}

// reviewStageRun runs one round with every dispatch's reviewer at once (they share shards and claims).
func (d *reviewLoop) reviewStageRun(ctx context.Context, req pipeline.ExecRequest, dispatches []pipeline.ResolvedDispatch) ([]pipeline.DispatchResult, error) {
	defer d.timed(stageReview, req.Round, time.Now())
	d.startLandTest(ctx)
	d.useDispatches(dispatches)
	setReviewProgress(d.job, fmt.Sprintf("round %d/%d", req.Round, d.o.Rounds))
	d.roundStart = time.Now()
	if d.o.Phase == phaseFinal {
		stop, _, err := d.finalRound(ctx, req.Round)
		if err != nil {
			return nil, err
		}
		d.roundOutcome = d.finalOutcome(stop)
		return d.dispatchResults(dispatches), nil
	}
	stat := loopRoundStat{N: req.Round}
	err := d.review(ctx, &stat)
	stat.Ms = time.Since(d.roundStart).Milliseconds()
	d.stats = append(d.stats, stat)
	if err != nil {
		return nil, err
	}
	d.roundOutcome = d.reviewOutcome(req.Round)
	return d.dispatchResults(dispatches), nil
}

// useDispatches makes the stage's dispatches the round's reviewers; lower-trust marks carry over by position.
func (d *reviewLoop) useDispatches(dispatches []pipeline.ResolvedDispatch) {
	picked := reviewerList(d)
	rs, fallbacks := make([]Reviewer, len(dispatches)), map[string][]Reviewer{}
	for i, dp := range dispatches {
		rs[i] = Reviewer{Agent: dp.Routes[0].Agent, Model: dp.Routes[0].Model, SameFamily: i < len(picked) && picked[i].SameFamily}
		next := []Reviewer{} // listed even when empty: failover follows the dispatch's routes, never a fresh pick
		for _, fb := range dp.Routes[1:] {
			next = append(next, Reviewer{Agent: fb.Agent, Model: fb.Model})
		}
		fallbacks[reviewerKey(rs[i])] = next
	}
	d.reviewers, d.reviewer, d.fallbacks = rs, rs[0], fallbacks
}

// reviewOutcome maps the ledger's stop rule onto a stage status: clean passes, an open round fails into the repair.
func (d *reviewLoop) reviewOutcome(round int) pipeline.StageOutcome {
	out := pipeline.StageOutcome{Status: pipeline.StatusFailed, FindingsOpen: len(d.openFindings())}
	stop, done := d.st.stop()
	switch {
	case done && stop != "clean":
		out.Status, out.StopReason = pipeline.StatusStopped, stop
	case done && !d.owesFixes():
		out.Status, d.loopStop = pipeline.StatusPassed, "clean"
	case capped(d.o, round) && d.o.Phase == phaseSelf:
		out.StopReason = stopHandover // the runner names every other capped round "rounds"
	}
	return out
}

// finalOutcome passes a final round that is landable, so the land stage follows; the reported stop stays "final".
func (d *reviewLoop) finalOutcome(stop string) pipeline.StageOutcome {
	out := pipeline.StageOutcome{Status: pipeline.StatusStopped, StopReason: stop, FindingsOpen: len(d.openFindings())}
	if landable(d, stop) {
		out.Status, out.StopReason, d.loopStop = pipeline.StatusPassed, "", stop
	}
	return out
}

// dispatchResults reports each reviewer's own open findings; the stage outcome comes from the round (see stageRunner).
func (d *reviewLoop) dispatchResults(dispatches []pipeline.ResolvedDispatch) []pipeline.DispatchResult {
	counts := map[string]int{}
	for _, f := range d.openFindings() {
		counts[findingReviewer(f.ID)]++
	}
	results := make([]pipeline.DispatchResult, len(dispatches))
	for i, dp := range dispatches {
		out := pipeline.StageOutcome{Status: pipeline.StatusPassed, FindingsOpen: counts[dp.ID]}
		if out.FindingsOpen > 0 {
			out.Status = pipeline.StatusFailed
		}
		results[i] = pipeline.DispatchResult{DispatchID: dp.ID, Outcome: out}
	}
	return results
}

// fixStageRun is the repair: the single writer re-reads every open finding, then the next round reviews again.
func (d *reviewLoop) fixStageRun(ctx context.Context, req pipeline.ExecRequest) (pipeline.StageOutcome, error) {
	defer d.timed(stageFix, req.Round, time.Now())
	if len(req.Routes) > 0 && req.Routes[0].Agent != "" {
		d.fixer = req.Routes[0].Agent
	}
	stat := &d.stats[len(d.stats)-1]
	stop, done := d.fix(ctx, stat)
	stat.Ms = time.Since(d.roundStart).Milliseconds()
	if done {
		return pipeline.StageOutcome{Status: pipeline.StatusStopped, StopReason: stop}, nil
	}
	return pipeline.StageOutcome{Status: pipeline.StatusPassed}, nil
}

// recheckStageRun re-runs the simplify gate on the reviewed tree; a stop it changes halts the pipeline before land.
func (d *reviewLoop) recheckStageRun(ctx context.Context, _ pipeline.ExecRequest) (pipeline.StageOutcome, error) {
	defer d.timed(stageRecheck, 0, time.Now())
	passed := d.loopStop
	if d.loopStop = d.settleSimplify(ctx, passed); d.loopStop != passed {
		return pipeline.StageOutcome{Status: pipeline.StatusStopped, StopReason: d.loopStop}, nil
	}
	return pipeline.StageOutcome{Status: pipeline.StatusPassed}, nil
}

// landStageRun stamps the review verdict and, with --land, lands the lane; a land failure is kept for the report.
func (d *reviewLoop) landStageRun(ctx context.Context, _ pipeline.ExecRequest) (pipeline.StageOutcome, error) {
	defer d.timed(stageLand, 0, time.Now())
	passed := pipeline.StageOutcome{Status: pipeline.StatusPassed}
	if loopResultCode(d, d.loopStop) != 0 { // a landable final round without --land: nothing to stamp or land
		return passed, nil
	}
	if d.conceptDir == "" {
		if err := stampLaneReview(ctx, d); err != nil {
			loopLogf("lane review note skipped: %v", err)
		}
	}
	if d.o.Land {
		d.joinLandTest(false) // the train's test then skips every package the early run stamped
		if d.landErr = landReviewLoop(ctx, d); d.landErr != nil {
			return pipeline.StageOutcome{Status: pipeline.StatusStopped, StopReason: stageLand}, nil
		}
	}
	return passed, nil
}

// fixStrategies are the compete pass's briefs: the usual narrow patch, and the rewrite a returning finding calls for.
var fixStrategies = []struct{ name, brief string }{
	{"patch", "Strategy: make the smallest edit that resolves each finding."},
	{"rewrite", "Strategy: these findings survived an earlier fix pass; rewrite the mechanism they share, do not patch it again."},
}

// fixCandidate is one strategy's result: its worktree, the patch it made against the lane's HEAD and its outcomes.
type fixCandidate struct {
	name, dir, patch string
	outs             []fixOutcome
	usage            wire.Usage
	err              error
}

// competeFix runs each strategy in its own worktree of the lane's HEAD at once and applies the winner's patch.
func competeFix(ctx context.Context, d *reviewLoop, stat *loopRoundStat, open []roundFinding) ([]fixOutcome, error) {
	head, err := gitx.New(d.root).RevParse(ctx, "HEAD")
	if err != nil {
		return nil, err
	}
	cands := make([]fixCandidate, len(fixStrategies))
	var wg sync.WaitGroup
	for i, s := range fixStrategies {
		wg.Go(func() { cands[i] = d.runCandidate(ctx, s.name, s.brief, head, open) })
	}
	wg.Wait()
	var passed []fixCandidate
	for _, c := range cands {
		defer removeResolverWorktree(context.WithoutCancel(ctx), d.root, c.dir)
		addFixTokens(d.job, stat, c.usage)
		if c.err != nil {
			loopLogf("compete: %s dropped: %v", c.name, c.err)
			continue
		}
		passed = append(passed, c)
	}
	if len(passed) == 0 {
		return nil, errors.New("compete: no candidate fixed the findings and passed the static gate")
	}
	win := passed[0]
	if len(passed) > 1 {
		win = passed[judgeCandidates(d, stat, open, passed)]
	}
	loopLogf("compete: %s wins of %d candidate(s)", win.name, len(passed))
	return win.outs, applyPatch(ctx, d.root, win.patch)
}

// runCandidate fixes the findings under one strategy in a fresh worktree; err is set when the fixer or the gate failed.
func (d *reviewLoop) runCandidate(ctx context.Context, name, brief, head string, open []roundFinding) fixCandidate {
	c := fixCandidate{name: name}
	_, main := paths.CheckoutOf(d.root)
	parent := filepath.Join(paths.LaneRoot(main), ".compete")
	if c.err = os.MkdirAll(parent, 0o755); c.err != nil {
		return c
	}
	// A unique empty dir per pass: concurrent passes on same-named lanes at one HEAD never share or remove it.
	dir, err := os.MkdirTemp(parent, filepath.Base(d.root)+"-"+name+"-"+head[:min(12, len(head))]+"-")
	if c.err = err; c.err != nil {
		return c
	}
	c.dir = dir // set before the add: the caller's cleanup then also removes a half-made worktree
	if _, c.err = gitx.New(d.root).Write(ctx, "worktree", "add", "--detach", dir, head); c.err != nil {
		return c
	}
	generated := generatedSnapshot(dir)
	prompt := fixOncePrompt(dir, "", open, nativeSchema(d.fixer)) + brief + "\n"
	if c.outs, c.usage, c.err = d.runFixer(dir, prompt, true); c.err != nil {
		return c
	}
	if c.err = refreshGenerated(dir, generated); c.err != nil { // the gate and patch see regenerated files
		return c
	}
	if c.err = (simplifyStage{root: dir, cwd: dir, base: head, fixer: d.fixer}).gate(ctx); c.err != nil {
		return c
	}
	if _, c.err = gitx.New(dir).Write(ctx, "add", "-A"); c.err == nil {
		c.patch, c.err = gitReadRaw(ctx, dir, "diff", "--cached", "--binary", "HEAD")
	}
	return c
}

// judgeCandidates asks the round's first reviewer, not of the fixer's family, which patch to keep; else the first.
func judgeCandidates(d *reviewLoop, stat *loopRoundStat, open []roundFinding, cs []fixCandidate) int {
	var b strings.Builder
	b.WriteString("Mode: read-only review\n\nCandidate patches fix the findings below. Pick the one that resolves more of " +
		"them correctly with less risk; edit nothing.\n\nFindings:\n")
	writeFindings(&b, open, nil)
	for i, c := range cs {
		fmt.Fprintf(&b, "\nCandidate %d:\n%s\n", i+1, c.patch)
	}
	b.WriteString("\nName the candidate to keep by its number, alone on a line.\n")
	judge, schema := reviewerList(d)[0].Agent, ""
	if nativeSchema(judge) {
		schema = judgePickSchema
	}
	env, err := askLeaf(judge, d.root, b.String(), schema)
	addFixTokens(d.job, stat, env.Usage.Value())
	if err == nil && env.Error != nil {
		err = errors.New(env.Error.Message)
	}
	if err != nil {
		loopLogf("compete: the judge failed (%v); keeping %s", err, cs[0].name)
		return 0
	}
	if pick := judgedPick(env); pick >= 1 && pick <= len(cs) {
		return pick - 1
	}
	loopLogf("compete: the judge named no candidate; keeping %s", cs[0].name)
	return 0
}

// judgePick is the judge's typed answer; its schema is generated from it.
type judgePick struct {
	Pick int `json:"pick" jsonschema:"description=the number of the candidate to keep"`
}

var judgePickSchema = wire.SchemaFor[judgePick]()

// judgedPick is the typed pick, else the last line of the answer that is only a number (a report footer may follow it).
func judgedPick(env wire.Envelope) int {
	if len(env.Structured) > 0 {
		if p, _, err := wire.Decode[judgePick](string(env.Structured)); err == nil {
			return p.Pick
		}
	}
	for _, line := range slices.Backward(strings.Split(env.Answer, "\n")) {
		if n, err := strconv.Atoi(strings.TrimSpace(line)); err == nil {
			return n
		}
	}
	return 0
}

// applyPatch applies a candidate's patch to the lane, whose tree is the HEAD the patch was made against.
func applyPatch(ctx context.Context, root, patch string) error {
	if strings.TrimSpace(patch) == "" { // a candidate may contest every finding
		return nil
	}
	cmd := gitx.New(root).Command(ctx, false, "apply", "--whitespace=nowarn")
	cmd.Stdin = strings.NewReader(patch)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("compete: apply the winning patch: %w: %s", err, bytes.TrimSpace(out))
	}
	return nil
}
