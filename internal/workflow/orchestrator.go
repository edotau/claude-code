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
	"github.com/edotau/claude-code/internal/platform/parallel"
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

// ParallelBranch is one concurrent lane inside ParallelOrchestrator: either a single job or a sequential sub-pipeline.
type ParallelBranch[S any] struct {
	Name     string
	Workflow Workflow[S]
}

// BranchFunc builds a single-job parallel branch from a StageFunc.
func BranchFunc[S any](name string, fn StageFunc[S]) ParallelBranch[S] {
	return ParallelBranch[S]{Name: strings.TrimSpace(name), Workflow: FuncWorkflow(name, fn)}
}

// BranchSequential builds a parallel lane whose own work is a sequential chain of steps completed one after another.
func BranchSequential[S any](name string, steps ...SequentialStep[S]) ParallelBranch[S] {
	return ParallelBranch[S]{Name: strings.TrimSpace(name), Workflow: NewSequentialOrchestrator(name, steps...)}
}

// BranchWorkflow adapts any Workflow[S] (SubWorkflow, Loop, Sequential, Goroutines, or AgentWorkflow) as a branch.
func BranchWorkflow[S any](wf Workflow[S]) ParallelBranch[S] {
	if wf == nil {
		return ParallelBranch[S]{}
	}
	return ParallelBranch[S]{Name: wf.Name(), Workflow: wf}
}

// ParallelBranchResult records one branch's outcome in deterministic declaration order.
type ParallelBranchResult[S any] struct {
	Index    int
	Name     string
	State    S
	Duration time.Duration
	Err      error
}

// ParallelConfig controls failure policy, concurrency, timeout, input isolation, and deterministic result merging.
type ParallelConfig[S any] struct {
	Policy            ParallelPolicy
	Concurrency       int
	Timeout           time.Duration
	UseContextLimiter bool
	Clone             func(S) S
	Merge             func(base S, results []ParallelBranchResult[S]) (S, error)
}

// ParallelOrchestrator runs single jobs or sequential sub-pipelines concurrently and folds results in plan order.
type ParallelOrchestrator[S any] struct {
	name     string
	cfg      ParallelConfig[S]
	branches []ParallelBranch[S]
	mu       sync.RWMutex
}

// NewParallelOrchestrator creates a reusable parallel workflow supporting single jobs and sequential lane branches.
func NewParallelOrchestrator[S any](
	name string, cfg ParallelConfig[S], branches ...ParallelBranch[S],
) *ParallelOrchestrator[S] {
	if cfg.Policy == "" {
		cfg.Policy = ParallelAllMustPass
	}
	return &ParallelOrchestrator[S]{
		name:     cmp.Or(strings.TrimSpace(name), "parallel"),
		cfg:      cfg,
		branches: slices.Clone(branches),
	}
}

// Name returns the orchestrator's identifier, implementing Workflow[S].
func (o *ParallelOrchestrator[S]) Name() string {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.name
}

// RegisterBranch adds one concurrent branch to o.
func (o *ParallelOrchestrator[S]) RegisterBranch(b ParallelBranch[S]) error {
	if b.Workflow == nil {
		return fmt.Errorf("parallel orchestrator: nil workflow for branch %q", b.Name)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.branches = append(o.branches, b)
	return nil
}

// Stop clears registered branches.
func (o *ParallelOrchestrator[S]) Stop() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.branches = nil
}

// Dispatch runs all branches concurrently up to Concurrency and merges results deterministically in declaration order.
func (o *ParallelOrchestrator[S]) Dispatch(ctx context.Context, base S) (S, error) {
	o.mu.RLock()
	name, cfg, branches := o.name, o.cfg, slices.Clone(o.branches)
	o.mu.RUnlock()
	if len(branches) == 0 {
		return base, fmt.Errorf("parallel orchestrator %q: no branches defined", name)
	}
	runCtx, cancel := parallelContext(ctx, cfg.Timeout)
	defer cancel()
	fanCtx, cancelFail := context.WithCancelCause(runCtx)
	defer cancelFail(nil)
	limit := cfg.Concurrency
	if limit <= 0 {
		limit = len(branches)
	}
	type indexed struct {
		idx int
		b   ParallelBranch[S]
	}
	items := make([]indexed, len(branches))
	for i, b := range branches {
		items[i] = indexed{idx: i, b: b}
	}
	results, _ := parallel.Map(context.WithoutCancel(fanCtx), limit, items, func(_ context.Context, it indexed) (ParallelBranchResult[S], error) {
		res := runParallelBranch(fanCtx, name, cfg, it.idx, it.b, base)
		if res.Err != nil && cfg.Policy == ParallelFailFast {
			cancelFail(res.Err)
		}
		return res, nil
	})
	return finishParallel(name, cfg, base, results)
}

func parallelContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}
	return ctx, func() {}
}

func runParallelBranch[S any](
	ctx context.Context, wfName string, cfg ParallelConfig[S], idx int, b ParallelBranch[S], base S,
) ParallelBranchResult[S] {
	bName := cmp.Or(strings.TrimSpace(b.Name), fmt.Sprintf("branch-%d", idx+1))
	res := ParallelBranchResult[S]{Index: idx, Name: bName}
	if b.Workflow == nil {
		res.Err = fmt.Errorf("parallel branch %s: nil workflow", bName)
		return res
	}
	if err := ctx.Err(); err != nil {
		res.Err = err
		return res
	}
	if cfg.UseContextLimiter {
		if acquire := LimiterFromContext(ctx); acquire != nil {
			release, err := acquire(ctx)
			if err != nil {
				res.Err = err
				return res
			}
			defer release()
		}
	}
	in := base
	if cfg.Clone != nil {
		in = cfg.Clone(base)
	}
	started := time.Now()
	emitStageEvent(ctx, wfName, bName, "", "", "", EventStageStart, "", 0, nil)
	out, err := b.Workflow.Dispatch(ctx, in)
	res.State, res.Duration, res.Err = out, time.Since(started), err
	st := status.WorkPassed
	if err != nil {
		st = status.WorkFailed
	}
	emitStageEvent(ctx, wfName, bName, "", "", "", EventStageComplete, st, float64(res.Duration)/float64(time.Millisecond), err)
	return res
}

func finishParallel[S any](
	name string, cfg ParallelConfig[S], base S, results []ParallelBranchResult[S],
) (S, error) {
	var errs []error
	succeeded := 0
	for _, r := range results {
		if r.Err != nil {
			errs = append(errs, fmt.Errorf("branch %s: %w", r.Name, r.Err))
		} else {
			succeeded++
		}
	}
	merged := base
	if cfg.Merge != nil {
		var mErr error
		merged, mErr = cfg.Merge(base, results)
		if mErr != nil {
			return merged, fmt.Errorf("parallel orchestrator %q merge: %w", name, mErr)
		}
	} else {
		for _, r := range results {
			if r.Err == nil {
				merged = r.State
			}
		}
	}
	if len(errs) == 0 {
		return merged, nil
	}
	if cfg.Policy == ParallelBestEffort && succeeded > 0 {
		return merged, nil
	}
	return merged, errors.Join(errs...)
}
