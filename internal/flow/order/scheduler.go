package order

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/parallel"
)

// StepExecutor is the only dispatch boundary; implementations must honor cancellation and finish cleanup on return.
type StepExecutor interface {
	RunStep(context.Context, subagents.LaunchSpec) (subagents.Completion, error)
}

// Executor is the short spelling used by workflow integrations.
type Executor = StepExecutor

// StepResumer attaches to a recorded attempt instead of launching a duplicate after owner recovery.
type StepResumer interface {
	ResumeStep(context.Context, subagents.Trace) (subagents.Completion, error)
}

// StepBuilder resolves routing and workdir explicitly; it must retain trace and assign a unique Dispatch ID.
type StepBuilder func(context.Context, subagents.Order, subagents.Stage, subagents.StepDef, subagents.Trace) (subagents.LaunchSpec, error)

// Scheduler executes orders concurrently and stages sequentially, bounding every actual dispatch globally.
type Scheduler struct {
	Executor    StepExecutor
	Store       *RunStore
	BuildStep   StepBuilder
	Builtins    map[string]StepExecutor
	Concurrency int
	Gates       map[ids.GateKey]status.GateStatus
}

type scheduling struct {
	scheduler *Scheduler
	run       subagents.Run
	graph     *DAG
	slots     chan struct{}
	snapshot  RunStatus
}

// Run acquires run-level ownership. A live holder is returned as status, without stealing or launching work.
func (s *Scheduler) Run(ctx context.Context, run subagents.Run) (out RunStatus, err error) {
	d, err := s.prepare(run)
	if err != nil {
		return out, err
	}
	owner, err := CurrentOwner()
	if err != nil {
		return out, err
	}
	claim, err := owner.Acquire(s.Store)
	if err != nil {
		return out, err
	}
	if !claim.Acquired {
		return s.Store.Load()
	}
	defer func() { err = errors.Join(err, owner.Release(s.Store)); out, err = loadJoined(s.Store, err) }()
	out, err = s.Store.Load()
	if err != nil {
		return out, err
	}
	if state := out.Nodes[string(run.ID)]; state == status.WorkPassed || state == status.WorkCanceled {
		return out, nil
	}
	run.Waves, _ = d.Waves()
	run.Edges = d.Edges()
	if err := s.Store.SaveDefinition(run); err != nil {
		return out, err
	}
	rt := &scheduling{scheduler: s, run: run, graph: d, slots: make(chan struct{}, max(1, s.Concurrency)), snapshot: out}
	err = rt.execute(ctx)
	return out, err
}

func (s *Scheduler) prepare(run subagents.Run) (*DAG, error) {
	if s.Store == nil || s.Executor == nil || s.BuildStep == nil {
		return nil, errors.New("scheduler: store, executor and builder required")
	}
	if s.Store.run != run.ID {
		return nil, errors.New("scheduler: store belongs to another run")
	}
	d, err := NewDAG(run.Orders, run.Edges...)
	if err != nil {
		return nil, err
	}
	return d, validateStages(run.Orders)
}

func loadJoined(s *RunStore, previous error) (RunStatus, error) {
	out, err := s.Load()
	return out, errors.Join(previous, err)
}

func validateStages(orders []subagents.Order) error {
	for _, o := range orders {
		seen := map[ids.StageKey]bool{}
		for _, stage := range o.Stages {
			if !stage.Key.IsValid() || seen[stage.Key] || !stage.Kind.IsValid() {
				return fmt.Errorf("order %s: invalid stage %q", o.Key, stage.Key)
			}
			seen[stage.Key] = true
			if err := validateStage(stage); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateStage(stage subagents.Stage) error {
	if stage.OnFail != nil {
		return fmt.Errorf("stage %s: repair stages require an explicitly configured repair workflow", stage.Key)
	}
	if len(stage.Steps) > 1 && !stage.ReadOnly {
		return fmt.Errorf("stage %s: shared-workdir fan-out must be read-only", stage.Key)
	}
	steps := map[ids.StepKey]bool{}
	for _, step := range stage.Steps {
		if !step.Key.IsValid() || steps[step.Key] {
			return fmt.Errorf("stage %s: invalid step %q", stage.Key, step.Key)
		}
		steps[step.Key] = true
	}
	return nil
}

type orderDone struct {
	key   ids.OrderKey
	state status.WorkStatus
	err   error
}

func (r *scheduling) execute(ctx context.Context) error {
	trace := subagents.Trace{Run: r.run.ID}
	if err := r.start(trace, "run"); err != nil {
		return err
	}
	errs := r.dispatchReadyQueue(ctx)
	next, loadErr := r.scheduler.Store.Load()
	if loadErr != nil {
		return errors.Join(append(errs, loadErr)...)
	}
	r.snapshot = next
	if err := r.skipDependents(); err != nil {
		return errors.Join(append(errs, err)...)
	}
	final := r.finalState(ctx)
	err := r.record(trace, "run", final, nil, "")
	return errors.Join(errors.Join(errs...), ctx.Err(), err)
}

func (r *scheduling) dispatchReadyQueue(ctx context.Context) []error {
	states := r.orderStates()
	inFlight := map[ids.OrderKey]bool{}
	doneCh := make(chan orderDone, max(1, len(r.run.Orders)))
	var errs []error
	failed := false
	for {
		if !failed && ctx.Err() == nil {
			for _, o := range r.readyOrdersFor(states, inFlight) {
				inFlight[o.Key] = true
				states[o.Key] = status.WorkRunning
				go func(ord subagents.Order) {
					st, err := r.runOrder(ctx, ord)
					doneCh <- orderDone{key: ord.Key, state: st, err: err}
				}(o)
			}
		}
		if len(inFlight) == 0 {
			break
		}
		ev := <-doneCh
		delete(inFlight, ev.key)
		states[ev.key] = ev.state
		if ev.err != nil {
			errs = append(errs, ev.err)
			failed = true
		} else if ev.state != status.WorkPassed {
			failed = true
		}
	}
	return errs
}

func (r *scheduling) readyOrdersFor(states map[ids.OrderKey]status.WorkStatus, inFlight map[ids.OrderKey]bool) []subagents.Order {
	ready := r.graph.ReadyOrders(states, r.scheduler.Gates)
	selected := map[ids.OrderKey]bool{}
	var out []subagents.Order
	for _, o := range ready {
		if !inFlight[o.Key] {
			selected[o.Key] = true
			out = append(out, o)
		}
	}
	for _, o := range r.run.Orders {
		if !selected[o.Key] && !inFlight[o.Key] && (states[o.Key] == status.WorkRunning || r.hasActiveStep(o.Key)) {
			out = append(out, o)
		}
	}
	return out
}

func (r *scheduling) hasActiveStep(key ids.OrderKey) bool {
	for _, trace := range r.snapshot.Active {
		if trace.Order == r.run.ID.Order(key) && trace.Step != "" {
			return true
		}
	}
	return false
}

func (r *scheduling) orderStates() map[ids.OrderKey]status.WorkStatus {
	out := map[ids.OrderKey]status.WorkStatus{}
	for _, o := range r.run.Orders {
		out[o.Key] = r.snapshot.Nodes[string(r.run.ID.Order(o.Key))]
		if out[o.Key] == "" {
			out[o.Key] = orderState(o, nil)
		}
	}
	return out
}

func (r *scheduling) skipDependents() error {
	states := r.orderStates()
	for range len(r.run.Orders) {
		for _, o := range r.run.Orders {
			if states[o.Key] != status.WorkPending && states[o.Key] != status.WorkBlocked {
				continue
			}
			for _, dep := range r.graph.deps[o.Key] {
				if !states[dep].Terminal() || states[dep] == status.WorkPassed {
					continue
				}
				t := subagents.Trace{Run: r.run.ID, Order: r.run.ID.Order(o.Key)}
				if err := r.record(t, "order", status.WorkSkipped, nil, "dep-failed"); err != nil {
					return err
				}
				states[o.Key], r.snapshot.Nodes[string(t.Order)] = status.WorkSkipped, status.WorkSkipped
				break
			}
		}
	}
	return nil
}

func (r *scheduling) finalState(ctx context.Context) status.WorkStatus {
	if ctx.Err() != nil {
		return status.WorkCanceled
	}
	passed := false
	result := status.WorkPassed
	for _, s := range r.orderStates() {
		if s == status.WorkFailed {
			return status.WorkFailed
		}
		if s == status.WorkPassed {
			passed = true
		}
		if s != status.WorkPassed && s != status.WorkSkipped && s != status.WorkCanceled {
			result = status.WorkStopped
		}
	}
	if !passed {
		return status.WorkStopped
	}
	return result
}

func (r *scheduling) runOrder(ctx context.Context, o subagents.Order) (status.WorkStatus, error) {
	t := subagents.Trace{Run: r.run.ID, Order: r.run.ID.Order(o.Key), Lane: o.Lane}
	if err := r.start(t, "order"); err != nil {
		return status.WorkStopped, err
	}
	result := status.WorkPassed
	var runErr error
	if len(o.Stages) == 0 {
		result, runErr = status.WorkStopped, fmt.Errorf("order %s has no resolved stages", o.Key)
	}
	for _, stage := range o.Stages {
		if stage.Repair {
			continue
		}
		st := t
		st.Stage = t.Order.Stage(stage.Key)
		if r.snapshot.Nodes[string(st.Stage)] == status.WorkPassed {
			continue
		}
		result, runErr = r.runStage(ctx, o, stage, st)
		if result != status.WorkPassed || runErr != nil {
			break
		}
	}
	return result, errors.Join(runErr, r.record(t, "order", result, nil, ""))
}

func (r *scheduling) runStage(ctx context.Context, o subagents.Order, stage subagents.Stage, t subagents.Trace) (status.WorkStatus, error) {
	if err := r.start(t, "stage"); err != nil {
		return status.WorkStopped, err
	}
	steps := stage.Steps
	if len(steps) == 0 {
		steps = []subagents.StepDef{{Key: ids.StepMain}}
	}
	results, _ := parallel.Map(context.WithoutCancel(ctx), cap(r.slots), steps, func(_ context.Context, step subagents.StepDef) (stepResult, error) {
		trace := t
		trace.Step = t.Stage.Step(1, step.Key)
		return r.runStep(ctx, o, stage, step, trace), nil
	})
	result := status.WorkPassed
	var errs []error
	for _, item := range results {
		if item.state != status.WorkPassed {
			result = item.state
		}
		errs = append(errs, item.err)
	}
	errs = append(errs, r.record(t, "stage", result, nil, ""))
	return result, errors.Join(errs...)
}

type stepResult struct {
	state status.WorkStatus
	err   error
}

func (r *scheduling) runStep(ctx context.Context, o subagents.Order, stage subagents.Stage, step subagents.StepDef, t subagents.Trace) stepResult {
	if r.snapshot.Nodes[string(t.Step)] == status.WorkPassed {
		return stepResult{state: status.WorkPassed}
	}
	exec := r.scheduler.Executor
	if stage.Kind == subagents.StageBuiltin {
		exec = r.scheduler.Builtins[stage.Use]
	}
	if exec == nil {
		return stepResult{status.WorkStopped, fmt.Errorf("no executor for %s", stage.Use)}
	}
	select {
	case r.slots <- struct{}{}:
	case <-ctx.Done():
		return stepResult{status.WorkCanceled, ctx.Err()}
	}
	defer func() { <-r.slots }()
	if err := ctx.Err(); err != nil {
		return stepResult{status.WorkCanceled, err}
	}
	completion, active, err := r.attempt(ctx, exec, o, stage, step, t)
	t = active
	if t.Dispatch == "" {
		return stepResult{status.WorkStopped, err}
	}
	completion = failedCompletion(completion, t, err)
	state := stageCompletionStatus(stage, completion, err)
	if completion.Trace.Step != t.Step || completion.Trace.Dispatch != t.Dispatch {
		return stepResult{status.WorkStopped, errors.Join(err, fmt.Errorf("completion identity mismatch for %s", t.Step))}
	}
	return stepResult{state, errors.Join(err, r.record(t, "step", state, &completion, ""))}
}

func stageCompletionStatus(stage subagents.Stage, c subagents.Completion, err error) status.WorkStatus {
	state := CompletionStatus(c, err)
	if stage.Role == subagents.RoleReviewer && c.FindingsOpen == nil && state == status.WorkPassed {
		return status.WorkStopped
	}
	return state
}

func (r *scheduling) attempt(ctx context.Context, exec StepExecutor, o subagents.Order, stage subagents.Stage, step subagents.StepDef, t subagents.Trace) (subagents.Completion, subagents.Trace, error) {
	if active, ok := r.snapshot.Active[string(t.Step)]; ok {
		resumer, ok := exec.(StepResumer)
		if !ok {
			return subagents.Completion{}, t, fmt.Errorf("step %s needs reattachment to %s", t.Step, active.Dispatch)
		}
		completion, err := resumer.ResumeStep(ctx, active)
		return completion, active, err
	}
	return r.launch(ctx, exec, o, stage, step, t)
}

func failedCompletion(c subagents.Completion, trace subagents.Trace, err error) subagents.Completion {
	if err == nil || c.Trace != (subagents.Trace{}) {
		return c
	}
	c.Trace, c.Status, c.Error = trace, status.DispatchFailed, err.Error()
	if errors.Is(err, context.Canceled) {
		c.Status = status.DispatchCanceled
	}
	return c
}

func (r *scheduling) launch(ctx context.Context, exec StepExecutor, o subagents.Order, stage subagents.Stage, step subagents.StepDef, t subagents.Trace) (subagents.Completion, subagents.Trace, error) {
	spec, err := r.scheduler.BuildStep(ctx, o, stage, step, t)
	if err != nil {
		return subagents.Completion{}, t, err
	}
	if spec.Trace.Step != t.Step || spec.Trace.Stage != t.Stage || spec.Trace.Order != t.Order || spec.Trace.Run != t.Run || !spec.Trace.Dispatch.IsValid() {
		return subagents.Completion{}, t, errors.New("step builder changed identity or omitted dispatch ID")
	}
	t = spec.Trace
	if err := r.record(t, "step", status.WorkRunning, nil, ""); err != nil {
		return subagents.Completion{}, t, err
	}
	completion, err := exec.RunStep(ctx, spec)
	return completion, t, err
}

func (r *scheduling) start(t subagents.Trace, kind string) error {
	key, err := nodeKey(t, kind, r.run.ID)
	if err != nil {
		return err
	}
	if r.snapshot.Nodes[key] == status.WorkRunning {
		return nil
	}
	if r.snapshot.Nodes[key] == status.WorkBlocked {
		if err := r.record(t, kind, status.WorkPending, nil, "unblocked"); err != nil {
			return err
		}
	}
	return r.record(t, kind, status.WorkRunning, nil, "")
}

func (r *scheduling) record(t subagents.Trace, kind string, to status.WorkStatus, c *subagents.Completion, why string) error {
	event := Transition{Trace: t, Kind: kind, To: to, Completion: c, Why: why}
	if c != nil {
		event.Disposition = status.DispositionAccepted
	}
	return r.scheduler.Store.Append(event)
}

// CompletionStatus keeps unjudged results, failed checks and unfinished relay children out of passed.
func CompletionStatus(c subagents.Completion, err error) status.WorkStatus {
	if errors.Is(err, context.Canceled) || c.Status == status.DispatchCanceled {
		return status.WorkCanceled
	}
	if errors.Is(err, context.DeadlineExceeded) || len(c.ChildrenRunning) > 0 {
		return status.WorkStopped
	}
	if err != nil || c.Status != status.DispatchOK {
		return status.WorkFailed
	}
	return judgedCompletion(c)
}

func judgedCompletion(c subagents.Completion) status.WorkStatus {
	if c.Verify != nil && c.Verify.Verdict != status.VerdictPass {
		if c.Verify.Verdict == status.VerdictNotRun {
			return status.WorkStopped
		}
		return status.WorkFailed
	}
	if c.FindingsOpen != nil && *c.FindingsOpen > 0 {
		return status.WorkFailed
	}
	if c.Handback == nil || c.Handback.Status == status.HandbackNeedsContext {
		return status.WorkStopped
	}
	if !c.Handback.Status.Done() {
		return status.WorkFailed
	}
	return status.WorkPassed
}

// BoundedExecutor shares one dispatch budget across nested workflows; no worker waits while holding a slot.
type BoundedExecutor struct {
	Executor    StepExecutor
	once        sync.Once
	Concurrency int
	slots       chan struct{}
}

// Acquire reserves one concurrency slot, returning a release function or ctx.Err() if canceled while waiting.
func (b *BoundedExecutor) Acquire(ctx context.Context) (func(), error) {
	b.once.Do(func() { b.slots = make(chan struct{}, max(1, b.Concurrency)) })
	select {
	case b.slots <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-b.slots
			return nil, err
		}
		var once sync.Once
		return func() { once.Do(func() { <-b.slots }) }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *BoundedExecutor) RunStep(ctx context.Context, spec subagents.LaunchSpec) (subagents.Completion, error) {
	release, err := b.Acquire(ctx)
	if err != nil {
		return subagents.Completion{}, err
	}
	defer release()
	return b.Executor.RunStep(ctx, spec)
}

// RunStepStream bounds streaming step execution under the shared slot cap when the underlying executor supports it.
func (b *BoundedExecutor) RunStepStream(
	ctx context.Context, spec subagents.LaunchSpec, onMsg func(subagents.StreamMsg),
) (subagents.Completion, error) {
	release, err := b.Acquire(ctx)
	if err != nil {
		return subagents.Completion{}, err
	}
	defer release()
	if sse, ok := b.Executor.(subagents.StreamStepExecutor); ok {
		return sse.RunStepStream(ctx, spec, onMsg)
	}
	return b.Executor.RunStep(ctx, spec)
}
