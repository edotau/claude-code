package ask

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"time"

	"github.com/edotau/claude-code/internal/agent/pipeline"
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
	if d.o.Phase != phaseFinal { // the final round only reviews: no fix pass follows it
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
	open := d.openFindings()
	results := make([]pipeline.DispatchResult, len(dispatches))
	for i, dp := range dispatches {
		out := pipeline.StageOutcome{Status: pipeline.StatusPassed}
		for _, f := range open {
			if findingReviewer(f.ID) == dp.ID {
				out.FindingsOpen++
				out.Status = pipeline.StatusFailed
			}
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
