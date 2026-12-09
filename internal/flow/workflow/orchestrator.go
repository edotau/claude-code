package workflow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/pattern"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// StageFunc executes one typed workflow step on state S and returns the updated state.
type StageFunc[S any] func(ctx context.Context, state S) (S, error)

// Workflow is the uniform orchestration interface implemented by Loop, Sequential, Parallel, SubWorkflow,
// Route, Goroutines, AgentWorkflow, and adapted skilldoc Engines.
type Workflow[S any] interface {
	Name() string
	Dispatch(ctx context.Context, state S) (S, error)
}

type funcWorkflow[S any] struct {
	name string
	fn   StageFunc[S]
}

// FuncWorkflow wraps a typed StageFunc as a reusable Workflow[S].
func FuncWorkflow[S any](name string, fn StageFunc[S]) Workflow[S] {
	return funcWorkflow[S]{name: strings.TrimSpace(name), fn: fn}
}

func (w funcWorkflow[S]) Name() string { return cmp.Or(w.name, "step") }

func (w funcWorkflow[S]) Dispatch(ctx context.Context, state S) (S, error) {
	if w.fn == nil {
		return state, fmt.Errorf("workflow %q: nil handler", w.Name())
	}
	return w.fn(ctx, state)
}

// StartAsync executes any Workflow[S] on a background goroutine and delivers its final state on a buffered channel.
func StartAsync[S any](ctx context.Context, wf Workflow[S], initial S) <-chan LoopResult[S] {
	ch := make(chan LoopResult[S], 1)
	go func() {
		defer close(ch)
		if wf == nil {
			ch <- LoopResult[S]{State: initial, Err: errors.New("workflow: nil workflow")}
			return
		}
		st, err := wf.Dispatch(ctx, initial)
		ch <- LoopResult[S]{State: st, Err: err}
	}()
	return ch
}

type agentWorkflow[S any] struct {
	name  string
	rt    AgentRuntime
	cfg   AgentConfig
	build func(context.Context, S) (AgentCall, error)
	apply func(context.Context, S, subagents.Completion) (S, error)
}

// NewAgentWorkflow wraps one AgentConfig-backed agent invocation (claude/codex/copilot/gemini/opencode/Explore/Plan)
// as a composable Workflow[S] that resolves provider/runner options through AgentRuntime.
func NewAgentWorkflow[S any](
	name string, rt AgentRuntime, cfg AgentConfig,
	build func(context.Context, S) (AgentCall, error),
	apply func(context.Context, S, subagents.Completion) (S, error),
) Workflow[S] {
	return agentWorkflow[S]{name: strings.TrimSpace(name), rt: rt, cfg: cfg, build: build, apply: apply}
}

func (w agentWorkflow[S]) Name() string { return cmp.Or(w.name, w.cfg.AgentType, "agent") }

func (w agentWorkflow[S]) Dispatch(ctx context.Context, state S) (S, error) {
	if w.build == nil {
		return state, fmt.Errorf("workflow %q: build callback is required", w.Name())
	}
	call, err := w.build(ctx, state)
	if err != nil {
		return state, err
	}
	call.Key = cmp.Or(call.Key, w.Name())
	call.Config = mergeCallConfig(w.cfg, call.Config)
	started := time.Now()
	emitStageEvent(ctx, w.Name(), call.Key, call.Config.AgentType, string(call.Config.Route.Runner), "", EventStageStart, "", 0, nil)
	comp, err := w.rt.DispatchCall(ctx, call)
	elapsed := float64(time.Since(started)) / float64(time.Millisecond)
	if err != nil {
		emitStageEvent(ctx, w.Name(), call.Key, call.Config.AgentType, string(comp.Route.Runner), comp.Route.DisplayModel(), EventStageComplete, status.WorkFailed, elapsed, err)
		return state, err
	}
	if comp.Status != status.DispatchOK {
		runErr := fmt.Errorf("agent %s failed (%s): %s", call.Config.AgentType, comp.Status, comp.Error)
		emitStageEvent(ctx, w.Name(), call.Key, call.Config.AgentType, string(comp.Route.Runner), comp.Route.DisplayModel(), EventStageComplete, status.WorkFailed, elapsed, runErr)
		return state, runErr
	}
	next := state
	if w.apply != nil {
		next, err = w.apply(ctx, state, comp)
	}
	st := status.WorkPassed
	if err != nil {
		st = status.WorkFailed
	}
	emitStageEvent(ctx, w.Name(), call.Key, call.Config.AgentType, string(comp.Route.Runner), comp.Route.DisplayModel(), EventStageComplete, st, elapsed, err)
	return next, err
}

func mergeCallConfig(base, override AgentConfig) AgentConfig {
	if override.AgentType == "" && isZeroOverlay(override.Route) && len(override.AvailableRunners) == 0 {
		return base
	}
	out := base
	if override.AgentType != "" {
		out.AgentType = override.AgentType
	}
	if override.Role != "" {
		out.Role = override.Role
	}
	out = out.WithOverlay(override.Route)
	if len(override.Uses) > 0 {
		out.Uses = override.Uses
	}
	if override.ReadOnly {
		out.ReadOnly = true
	}
	return out
}

func isZeroOverlay(ov route.Overlay) bool {
	return ov.Agent == "" && ov.Provider == "" && ov.Profile == "" && ov.Model == "" &&
		ov.Runner == "" && ov.Tier == "" && ov.Effort == "" && ov.Pool == "" &&
		ov.Fallback == "" && !ov.Direct && len(ov.Env) == 0
}

type docWorkflow[S any] struct {
	name string
	step pattern.Step[S, S]
}

// NewDocWorkflow adapts a declarative skilldoc.Doc + Engine into the standard Workflow[S] interface.
func NewDocWorkflow[S any](
	eng *Engine, doc *skilldoc.Doc, exec Executor, opts SubWorkflowOptions[S, S],
) (Workflow[S], error) {
	step, err := AsStep(eng, doc, exec, opts)
	if err != nil {
		return nil, err
	}
	name := cmp.Or(strings.TrimSpace(opts.Name), strings.TrimSpace(doc.Name), "doc")
	return docWorkflow[S]{name: name, step: step}, nil
}

func (w docWorkflow[S]) Name() string { return w.name }

func (w docWorkflow[S]) Dispatch(ctx context.Context, state S) (S, error) {
	res, err := w.step.Run(ctx, pattern.Brief[S]{Input: state})
	if err != nil {
		return state, err
	}
	if res.Status == status.ResultFailed {
		if res.Err != nil {
			return res.Output, errors.New(res.Err.Message)
		}
		return res.Output, fmt.Errorf("workflow %q failed", w.name)
	}
	return res.Output, nil
}

func emitStageEvent(
	ctx context.Context, wfName, stage, agentType, runner, model string,
	kind EventKind, st status.WorkStatus, elapsedMS float64, err error,
) {
	emit := EventEmitterFromContext(ctx)
	if emit == nil {
		return
	}
	path, depth := NestingFromContext(ctx)
	ev := StreamEvent{
		Kind:      kind,
		Workflow:  wfName,
		Stage:     stage,
		AgentType: agentType,
		Runner:    runner,
		Model:     model,
		Path:      path,
		Depth:     depth,
		Status:    st,
		ElapsedMS: elapsedMS,
		At:        time.Now().UTC(),
	}
	if err != nil {
		ev.Error = err.Error()
	}
	emit(ev)
}
