package workflow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
)

// SequentialStep is one ordered step inside a SequentialOrchestrator; When skips the step when returning false.
type SequentialStep[S any] struct {
	Name string
	Run  StageFunc[S]
	When func(S) bool
}

// StepFunc builds a named SequentialStep from a StageFunc.
func StepFunc[S any](name string, fn StageFunc[S]) SequentialStep[S] {
	return SequentialStep[S]{Name: strings.TrimSpace(name), Run: fn}
}

// StepWorkflow adapts any Workflow[S] as one step inside a SequentialOrchestrator.
func StepWorkflow[S any](wf Workflow[S]) SequentialStep[S] {
	if wf == nil {
		return SequentialStep[S]{}
	}
	return SequentialStep[S]{Name: wf.Name(), Run: wf.Dispatch}
}

// SequentialHooks observes step boundaries and optionally adjusts state before each sequential step runs.
type SequentialHooks[S any] struct {
	BeforeStep func(ctx context.Context, step string, index int, state S) S
	AfterStep  func(ctx context.Context, step string, index int, state S, elapsed time.Duration, err error)
}

// SequentialOrchestrator executes registered steps strictly one after another in-process without subagent fan-out.
type SequentialOrchestrator[S any] struct {
	name  string
	steps []SequentialStep[S]
	hooks SequentialHooks[S]
	mu    sync.RWMutex
}

// NewSequentialOrchestrator creates a reusable in-process state-chaining sequential workflow.
func NewSequentialOrchestrator[S any](name string, steps ...SequentialStep[S]) *SequentialOrchestrator[S] {
	return &SequentialOrchestrator[S]{
		name:  cmp.Or(strings.TrimSpace(name), "sequential"),
		steps: slices.Clone(steps),
	}
}

// Name returns the orchestrator's identifier, implementing Workflow[S].
func (o *SequentialOrchestrator[S]) Name() string {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.name
}

// WithHooks attaches optional before/after lifecycle hooks to o and returns o for fluent wiring.
func (o *SequentialOrchestrator[S]) WithHooks(h SequentialHooks[S]) *SequentialOrchestrator[S] {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.hooks = h
	return o
}

// RegisterStep appends a named step handler to the sequential pipeline.
func (o *SequentialOrchestrator[S]) RegisterStep(name string, fn StageFunc[S]) error {
	if fn == nil {
		return fmt.Errorf("sequential orchestrator: nil handler for step %q", name)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.steps = append(o.steps, StepFunc(name, fn))
	return nil
}

// RegisterWorkflow appends any Workflow[S] (loop, parallel, subworkflow, or agent) as the next sequential step.
func (o *SequentialOrchestrator[S]) RegisterWorkflow(wf Workflow[S]) error {
	if wf == nil {
		return errors.New("sequential orchestrator: nil workflow")
	}
	return o.RegisterStep(wf.Name(), wf.Dispatch)
}

// Stop clears registered steps so the orchestrator can be disposed or repopulated cleanly.
func (o *SequentialOrchestrator[S]) Stop() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.steps = nil
}

// Dispatch runs every step sequentially in the caller's goroutine, chaining state S -> S without fan-out.
func (o *SequentialOrchestrator[S]) Dispatch(ctx context.Context, initial S) (S, error) {
	o.mu.RLock()
	name := o.name
	steps := slices.Clone(o.steps)
	hooks := o.hooks
	o.mu.RUnlock()
	if len(steps) == 0 {
		return initial, fmt.Errorf("sequential orchestrator %q: no steps defined", name)
	}
	state := initial
	for i, step := range steps {
		if err := ctx.Err(); err != nil {
			return state, err
		}
		next, stop, err := runSequentialStep(ctx, name, i, step, state, hooks)
		if err != nil {
			return state, err
		}
		state = next
		if stop {
			return state, nil
		}
	}
	return state, nil
}

func runSequentialStep[S any](
	ctx context.Context, wfName string, idx int, step SequentialStep[S], state S, hooks SequentialHooks[S],
) (S, bool, error) {
	stepName := cmp.Or(strings.TrimSpace(step.Name), fmt.Sprintf("step-%d", idx+1))
	if step.Run == nil {
		return state, false, fmt.Errorf("sequential step %s: nil handler", stepName)
	}
	if step.When != nil && !step.When(state) {
		emitStageEvent(ctx, wfName, stepName, "", "", "", EventStageComplete, status.WorkSkipped, 0, nil)
		return state, false, nil
	}
	if hooks.BeforeStep != nil {
		state = hooks.BeforeStep(ctx, stepName, idx, state)
	}
	started := time.Now()
	emitStageEvent(ctx, wfName, stepName, "", "", "", EventStageStart, "", 0, nil)
	next, err := step.Run(ctx, state)
	elapsed := time.Since(started)
	early := errors.Is(err, ErrEarlyExit)
	if early {
		err = nil
	}
	if hooks.AfterStep != nil {
		hooks.AfterStep(ctx, stepName, idx, next, elapsed, err)
	}
	st := status.WorkPassed
	if err != nil {
		st = status.WorkFailed
	}
	emitStageEvent(ctx, wfName, stepName, "", "", "", EventStageComplete, st, float64(elapsed)/float64(time.Millisecond), err)
	if err != nil {
		return state, false, fmt.Errorf("sequential step %s failed: %w", stepName, err)
	}
	return next, early, nil
}
