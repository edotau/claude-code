package pipeline

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/edotau/claude-code/internal/routing/agentconfig"
)

// Status is how a stage, dispatch or pipeline ended.
type Status string

const (
	StatusPassed  Status = "passed"
	StatusFailed  Status = "failed"  // findings or failure: triggers OnFail.Repair when rounds remain
	StatusStopped Status = "stopped" // a clean stop (churn, high-repeat, redesign): no repair, pipeline halts
)

// StopRounds is the stop reason of a stage still failing after its last check round.
const StopRounds = "rounds"

// ErrNextRoute marks an executor error as route-scoped: RunWithFallback moves on to the next route.
var ErrNextRoute = errors.New("route failed, next route may serve")

// ExecRequest is one execution: Routes are the resolved effective overlays in fallback order.
type ExecRequest struct {
	Pipeline   Pipeline
	Stage      Stage
	DispatchID string // "" for a single-dispatch stage
	Focus      string
	Round      int // 1-based check round; a repair carries the round it follows
	Routes     []agentconfig.Overlay
	Failed     *StageResult // the failed check a repair follows, so the repair sees what to fix; nil otherwise
}

// StageOutcome is what a handler reports; Data is handler-defined and passed through untouched.
type StageOutcome struct {
	Status       Status
	FindingsOpen int
	StopReason   string
	Data         any
}

// DispatchResult is one fan-out dispatch's outcome, in the stage's FanOut order.
type DispatchResult struct {
	DispatchID string
	Outcome    StageOutcome
}

// StageResult is a stage's last check round; Repairs holds each repair run between rounds.
type StageResult struct {
	StageID    string
	Rounds     int
	Outcome    StageOutcome
	Dispatches []DispatchResult
	Repairs    []StageResult
}

// RunResult is a pipeline's run: the stages that ran, in order, ending at the first one that did not pass.
type RunResult struct {
	PipelineID string
	Status     Status
	StopReason string
	Stages     []StageResult
}

// SkillExecutor runs a Skill stage or dispatch; it owns route fallback over req.Routes (see RunWithFallback).
type SkillExecutor func(ctx context.Context, req ExecRequest) (StageOutcome, error)

// BuiltinHandler runs a Builtin stage or dispatch.
type BuiltinHandler func(ctx context.Context, req ExecRequest) (StageOutcome, error)

// FanOutAggregator folds a fan-out stage's dispatch results into the stage outcome.
type FanOutAggregator func(stage Stage, dispatches []DispatchResult) StageOutcome

// BatchHandler runs every dispatch of a fan-out stage itself, for ones that share state; results keep their order.
type BatchHandler func(ctx context.Context, req ExecRequest, dispatches []ResolvedDispatch) ([]DispatchResult, error)

// Runner executes pipelines through injected handlers, so callers plug in real ones without import cycles.
type Runner struct {
	Skill     SkillExecutor
	Builtins  map[string]BuiltinHandler // keyed by Stage.Builtin
	Batches   map[string]BatchHandler   // keyed by Stage.Skill or Builtin: that fan-out stage's dispatches go to one call
	Aggregate FanOutAggregator          // nil = any stopped dispatch stops the stage, else any failed dispatch fails it
}

// Run validates p, then runs its stages in order until one does not pass; the result holds every stage that ran.
func (r Runner) Run(ctx context.Context, p Pipeline) (RunResult, error) {
	if err := p.Validate(); err != nil {
		return RunResult{}, err
	}
	res := RunResult{PipelineID: p.ID, Status: StatusPassed}
	for _, st := range p.Stages {
		if err := ctx.Err(); err != nil {
			res.Status, res.StopReason = StatusStopped, err.Error()
			return res, err
		}
		sr, err := r.runStage(ctx, p, st)
		res.Stages = append(res.Stages, sr)
		if err != nil || sr.Outcome.Status != StatusPassed {
			res.Status, res.StopReason = sr.Outcome.Status, sr.Outcome.StopReason
			return res, err
		}
	}
	return res, nil
}

// RunParallel runs independent pipelines concurrently, one goroutine each; results keep input order.
func (r Runner) RunParallel(ctx context.Context, pipelines []Pipeline) ([]RunResult, error) {
	results, errs := make([]RunResult, len(pipelines)), make([]error, len(pipelines))
	var wg sync.WaitGroup
	for i, p := range pipelines {
		wg.Go(func() {
			res, err := r.Run(ctx, p)
			results[i] = res
			if err != nil {
				errs[i] = fmt.Errorf("pipeline %d (%s): %w", i, p.ID, err)
			}
		})
	}
	wg.Wait()
	return results, errors.Join(errs...)
}

// runStage runs st's check rounds, with OnFail.Repair between failed rounds.
func (r Runner) runStage(ctx context.Context, p Pipeline, st Stage) (StageResult, error) {
	sr := StageResult{StageID: st.ID}
	for round := 1; ; round++ {
		if err := ctx.Err(); err != nil {
			sr.Outcome = cancelled(sr.Outcome, err)
			return sr, err
		}
		out, dispatches, err := r.check(ctx, p, st, round, nil)
		sr.Rounds, sr.Outcome, sr.Dispatches = round, out, dispatches
		if err != nil || out.Status != StatusFailed || st.OnFail == nil {
			return sr, err
		}
		if round >= st.OnFail.MaxRounds {
			sr.Outcome.StopReason = cmp.Or(sr.Outcome.StopReason, StopRounds)
			return sr, nil
		}
		if err := ctx.Err(); err != nil {
			sr.Outcome = cancelled(out, err)
			return sr, err
		}
		repair := st.OnFail.Repair
		failedCheck := sr
		rout, rdispatches, err := r.check(ctx, p, repair, round, &failedCheck)
		sr.Repairs = append(sr.Repairs, StageResult{StageID: repair.ID, Rounds: 1, Outcome: rout, Dispatches: rdispatches})
		if err != nil || rout.Status != StatusPassed {
			reason := cmp.Or(rout.StopReason, "repair "+repair.ID+" "+string(rout.Status))
			sr.Outcome = StageOutcome{Status: rout.Status, FindingsOpen: out.FindingsOpen, StopReason: reason, Data: out.Data}
			return sr, err
		}
	}
}

// check runs st once: its fan-out dispatches, or one execution carrying every effective route.
func (r Runner) check(ctx context.Context, p Pipeline, st Stage, round int, prior *StageResult) (StageOutcome, []DispatchResult, error) {
	if len(st.FanOut) > 0 {
		return r.fanOut(ctx, p, st, round, prior)
	}
	routes, err := EffectiveRoutes(p.Overlay, st)
	if err != nil {
		return failed(err), nil, err
	}
	out, err := r.exec(ctx, ExecRequest{Pipeline: p, Stage: st, Round: round, Routes: routes, Failed: prior})
	return out, nil, err
}

// fanOut runs every dispatch concurrently and waits for all; dispatch errors are joined, results keep FanOut order.
func (r Runner) fanOut(ctx context.Context, p Pipeline, st Stage, round int, prior *StageResult) (StageOutcome, []DispatchResult, error) {
	dispatches, err := EffectiveFanOut(p.Overlay, st)
	if err != nil {
		return failed(err), nil, err
	}
	results, err := r.runDispatches(ctx, p, st, dispatches, round, prior)
	if err != nil {
		return failed(err), results, err
	}
	if r.Aggregate == nil {
		return AggregateFanOut(st, results), results, nil
	}
	out, err := validStatus(r.Aggregate(st, results), "stage "+st.ID+": aggregator")
	return out, results, err
}

// runDispatches runs the stage's dispatches through its batch handler when it has one, else one exec each.
func (r Runner) runDispatches(ctx context.Context, p Pipeline, st Stage, dispatches []ResolvedDispatch, round int, prior *StageResult) ([]DispatchResult, error) {
	if batch := r.Batches[cmp.Or(st.Skill, st.Builtin)]; batch != nil {
		results, err := batch(ctx, ExecRequest{Pipeline: p, Stage: st, Round: round, Failed: prior}, dispatches)
		if err != nil {
			return results, fmt.Errorf("stage %s: %w", st.ID, err)
		}
		if len(results) != len(dispatches) {
			return results, fmt.Errorf("stage %s: batch handler returned %d results for %d dispatches", st.ID, len(results), len(dispatches))
		}
		for _, res := range results {
			if _, err := validStatus(res.Outcome, "dispatch "+res.DispatchID); err != nil {
				return results, err
			}
		}
		return results, nil
	}
	results, errs := make([]DispatchResult, len(dispatches)), make([]error, len(dispatches))
	var wg sync.WaitGroup
	for i, dispatch := range dispatches {
		wg.Go(func() {
			req := ExecRequest{Pipeline: p, Stage: st, DispatchID: dispatch.ID, Focus: dispatch.Focus, Round: round, Routes: dispatch.Routes, Failed: prior}
			out, err := r.exec(ctx, req)
			results[i] = DispatchResult{DispatchID: dispatch.ID, Outcome: out}
			if err != nil {
				errs[i] = fmt.Errorf("dispatch %s: %w", dispatch.ID, err)
			}
		})
	}
	wg.Wait()
	return results, errors.Join(errs...)
}

// AggregateFanOut is the default aggregator: a stopped dispatch stops the stage, else a failed one fails it.
func AggregateFanOut(_ Stage, dispatches []DispatchResult) StageOutcome {
	out := StageOutcome{Status: StatusPassed}
	for _, dispatch := range dispatches {
		out.FindingsOpen += dispatch.Outcome.FindingsOpen
		switch {
		case dispatch.Outcome.Status == StatusStopped && out.Status != StatusStopped,
			dispatch.Outcome.Status == StatusFailed && out.Status == StatusPassed:
			out.Status, out.StopReason = dispatch.Outcome.Status, dispatch.Outcome.StopReason
		}
	}
	return out
}

// exec calls the stage's handler and refuses an outcome whose status is not one of the three.
func (r Runner) exec(ctx context.Context, req ExecRequest) (StageOutcome, error) {
	run := r.Skill
	if name := req.Stage.Builtin; name != "" {
		run = SkillExecutor(r.Builtins[name])
		if run == nil {
			err := fmt.Errorf("stage %s: no handler for builtin %s", req.Stage.ID, name)
			return failed(err), err
		}
	}
	if run == nil {
		err := fmt.Errorf("stage %s: no skill executor", req.Stage.ID)
		return failed(err), err
	}
	out, err := run(ctx, req)
	if err != nil {
		err = fmt.Errorf("stage %s: %w", req.Stage.ID, err)
		return failed(err), err
	}
	return validStatus(out, "stage "+req.Stage.ID+": handler")
}

// validStatus refuses an outcome whose status is not one of the three; who names the source in the error.
func validStatus(out StageOutcome, who string) (StageOutcome, error) {
	switch out.Status {
	case StatusPassed, StatusFailed, StatusStopped:
		return out, nil
	}
	err := fmt.Errorf("%s returned unknown status %q", who, out.Status)
	return failed(err), err
}

// cancelled turns prev into a stopped outcome for a context cancelled before more work was dispatched.
func cancelled(prev StageOutcome, err error) StageOutcome {
	return StageOutcome{Status: StatusStopped, FindingsOpen: prev.FindingsOpen, StopReason: err.Error(), Data: prev.Data}
}

func failed(err error) StageOutcome {
	return StageOutcome{Status: StatusFailed, StopReason: err.Error()}
}

// RunWithFallback calls fn on each route in order, moving on only while fn's error wraps ErrNextRoute.
func RunWithFallback(ctx context.Context, routes []agentconfig.Overlay,
	fn func(context.Context, agentconfig.Overlay) (StageOutcome, error)) (StageOutcome, error) {
	if len(routes) == 0 {
		return StageOutcome{}, errors.New("no route to run")
	}
	var tried []error
	for _, route := range routes {
		if err := ctx.Err(); err != nil {
			return StageOutcome{}, errors.Join(append(tried, err)...)
		}
		out, err := fn(ctx, route)
		if err == nil || !errors.Is(err, ErrNextRoute) {
			return out, err
		}
		tried = append(tried, err)
	}
	return StageOutcome{}, errors.Join(tried...)
}
