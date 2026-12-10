package workflow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
	"github.com/edotau/claude-code/internal/workflow/pattern"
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

type roleWorkflow[S any] struct {
	name  string
	rt    RoleRuntime
	cfg   RoleConfig
	build func(context.Context, S) (RoleCall, error)
	apply func(context.Context, S, subagents.Completion) (S, error)
}

// NewRoleWorkflow wraps one RoleConfig-backed agent invocation (claude/codex/copilot/gemini/opencode/Explore/Plan)
// as a composable Workflow[S] that resolves provider/runner options through RoleRuntime.
func NewRoleWorkflow[S any](
	name string, rt RoleRuntime, cfg RoleConfig,
	build func(context.Context, S) (RoleCall, error),
	apply func(context.Context, S, subagents.Completion) (S, error),
) Workflow[S] {
	return roleWorkflow[S]{name: strings.TrimSpace(name), rt: rt, cfg: cfg, build: build, apply: apply}
}

func (w roleWorkflow[S]) Name() string { return cmp.Or(w.name, w.cfg.AgentType, "agent") }

func (w roleWorkflow[S]) Dispatch(ctx context.Context, state S) (S, error) {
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

func mergeCallConfig(base, override RoleConfig) RoleConfig {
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

// WaitMode controls how a GoroutineTask settles its After dependencies before claiming a slot.
type WaitMode string

const (
	// WaitAll waits until every After dependency has settled (default when empty).
	WaitAll WaitMode = "all"
	// WaitAny unblocks as soon as the first After dependency passes.
	WaitAny WaitMode = "any"
)

// WaitSpec configures dependency joining and live-state gating for one GoroutineTask.
type WaitSpec[S any] struct {
	Mode         WaitMode
	AllowSkipped bool         // when true, skipped After dependencies satisfy WaitAll unless all failed/skipped
	When         func(S) bool // evaluated on live state before slot acquisition; false marks WorkSkipped
}

// RouteDecision dynamically steers a running GoroutinesOrchestrator after a task settles.
type RouteDecision[S any] struct {
	Next      []string           // subset of RouteTargets to keep active; unlisted RouteTargets skip
	Skip      []string           // explicit downstream task keys to mark skipped
	Spawn     []GoroutineTask[S] // dynamic tasks injected into the live ready queue to fill free slots
	EarlyExit bool               // stops launching new tasks cleanly while draining in-flight work
}

// RouteFunc inspects authoritative state and the just-finished task state to produce a dynamic RouteDecision.
type RouteFunc[S any] func(ctx context.Context, state S, taskState S) (RouteDecision[S], error)

// RouteOrchestrator selects one registered target workflow per Dispatch based on live state.
type RouteOrchestrator[S any] struct {
	name     string
	pick     func(context.Context, S) (string, error)
	routes   map[string]Workflow[S]
	fallback Workflow[S]
	mu       sync.RWMutex
}

// NewRouteOrchestrator creates a reusable dynamic router workflow implementing Workflow[S].
func NewRouteOrchestrator[S any](
	name string, pick func(context.Context, S) (string, error), routes map[string]Workflow[S],
) *RouteOrchestrator[S] {
	copied := make(map[string]Workflow[S], len(routes))
	maps.Copy(copied, routes)
	return &RouteOrchestrator[S]{
		name:   cmp.Or(strings.TrimSpace(name), "route"),
		pick:   pick,
		routes: copied,
	}
}

// Name returns the router's identifier, implementing Workflow[S].
func (o *RouteOrchestrator[S]) Name() string {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.name
}

// RegisterRoute binds a target Workflow[S] under key.
func (o *RouteOrchestrator[S]) RegisterRoute(key string, target Workflow[S]) error {
	key = strings.TrimSpace(key)
	if key == "" || target == nil {
		return fmt.Errorf("route orchestrator %q: non-empty key and workflow required", o.Name())
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.routes[key] = target
	return nil
}

// WithFallback registers a fallback workflow invoked when pick returns an unregistered target key.
func (o *RouteOrchestrator[S]) WithFallback(target Workflow[S]) *RouteOrchestrator[S] {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.fallback = target
	return o
}

// Dispatch invokes pick on state, selects the matching workflow (or fallback), and dispatches it.
func (o *RouteOrchestrator[S]) Dispatch(ctx context.Context, state S) (S, error) {
	o.mu.RLock()
	name, pick, routes, fallback := o.name, o.pick, maps.Clone(o.routes), o.fallback
	o.mu.RUnlock()
	if pick == nil {
		return state, fmt.Errorf("route orchestrator %q: pick function is required", name)
	}
	if err := ctx.Err(); err != nil {
		return state, err
	}
	key, err := pick(ctx, state)
	if err != nil {
		return state, fmt.Errorf("route orchestrator %q pick: %w", name, err)
	}
	target := routes[strings.TrimSpace(key)]
	if target == nil {
		target = fallback
	}
	if target == nil {
		return state, fmt.Errorf("route orchestrator %q: unknown route %q", name, key)
	}
	started := time.Now()
	emitStageEvent(ctx, name, target.Name(), "", "", "", EventStageStart, "", 0, nil)
	next, err := target.Dispatch(ctx, state)
	st := status.WorkPassed
	if err != nil {
		st = status.WorkFailed
	}
	emitStageEvent(ctx, name, target.Name(), "", "", "", EventStageComplete, st, float64(time.Since(started))/float64(time.Millisecond), err)
	return next, err
}

// computeCriticalDepths returns each node's longest downstream chain length (1 for sinks) on an acyclic graph.
func computeCriticalDepths(deps map[string][]string) map[string]int {
	children := make(map[string][]string, len(deps))
	for node, parents := range deps {
		for _, p := range parents {
			children[p] = append(children[p], node)
		}
	}
	depths := make(map[string]int, len(deps))
	var visit func(string) int
	visit = func(node string) int {
		if d, ok := depths[node]; ok {
			return d
		}
		best := 1
		for _, ch := range children[node] {
			if cand := 1 + visit(ch); cand > best {
				best = cand
			}
		}
		depths[node] = best
		return best
	}
	for node := range deps {
		visit(node)
	}
	return depths
}
