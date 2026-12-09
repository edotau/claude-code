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
	"github.com/edotau/claude-code/internal/flow/order"
)

// GoroutineTask is one node in a mixed sequential + parallel concurrent slot-filling workflow.
// Workflow may be a single job, a SequentialOrchestrator lane chain, a Parallel/Loop workflow, or an AgentWorkflow.
type GoroutineTask[S any] struct {
	Key          string
	Workflow     Workflow[S]
	After        []string
	RouteTargets []string
	Owns         []string
	Wait         WaitSpec[S]
	Route        RouteFunc[S]
	Priority     int
	Inline       bool // runs immediately without consuming a worker slot (routers, gates, fast reducers)
}

// GoroutineTaskOutcome records one completed node for deterministic Merge folding.
type GoroutineTaskOutcome[S any] struct {
	Key      string
	Status   status.WorkStatus
	State    S
	Duration time.Duration
	Err      error
}

// GoroutinesReport summarizes task outcomes and slot utilization for a GoroutinesOrchestrator run.
type GoroutinesReport struct {
	Name              string            `json:"name"`
	Status            status.WorkStatus `json:"status"`
	TasksTotal        int               `json:"tasks_total"`
	TasksPassed       int               `json:"tasks_passed"`
	TasksSkipped      int               `json:"tasks_skipped"`
	TasksFailed       int               `json:"tasks_failed"`
	SlotPeak          int               `json:"slot_peak"`
	WallDuration      time.Duration     `json:"wall_duration"`
	TotalTaskDuration time.Duration     `json:"total_task_duration"`
}

// GoroutinesConfig sets slot capacity, failure policy, timeout, state isolation, and deterministic state merging.
type GoroutinesConfig[S any] struct {
	MaxSlots          int
	Policy            ParallelPolicy
	Timeout           time.Duration
	UseContextLimiter bool
	Clone             func(S) S
	Merge             func(ctx context.Context, current S, finished GoroutineTaskOutcome[S]) (S, error)
}

// GoroutinesOrchestrator schedules mixed sequential chains and parallel tasks concurrently without wave barriers,
// using Wait specs, dynamic Route decisions, live Owns conflict locks, and critical-path priority to keep slots full.
type GoroutinesOrchestrator[S any] struct {
	name  string
	cfg   GoroutinesConfig[S]
	tasks []GoroutineTask[S]
	mu    sync.RWMutex
}

// NewGoroutinesOrchestrator creates a reusable slot-filling mixed concurrent workflow orchestrator.
func NewGoroutinesOrchestrator[S any](
	name string, cfg GoroutinesConfig[S], tasks ...GoroutineTask[S],
) *GoroutinesOrchestrator[S] {
	if cfg.Policy == "" {
		cfg.Policy = ParallelAllMustPass
	}
	return &GoroutinesOrchestrator[S]{
		name:  cmp.Or(strings.TrimSpace(name), "goroutines"),
		cfg:   cfg,
		tasks: slices.Clone(tasks),
	}
}

// NewGoroutinesSubWorkflow wraps a GoroutinesOrchestrator as a depth-guarded SubWorkflow[S].
func NewGoroutinesSubWorkflow[S any](
	name string, cfg GoroutinesConfig[S], tasks ...GoroutineTask[S],
) *SubWorkflow[S] {
	return NewSubWorkflow(name, NewGoroutinesOrchestrator(name, cfg, tasks...))
}

// Name returns the orchestrator's identifier, implementing Workflow[S].
func (o *GoroutinesOrchestrator[S]) Name() string {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.name
}

// RegisterTask appends a task node to o before Dispatch.
func (o *GoroutinesOrchestrator[S]) RegisterTask(t GoroutineTask[S]) error {
	if strings.TrimSpace(t.Key) == "" || t.Workflow == nil {
		return fmt.Errorf("goroutines orchestrator %q: task key and workflow required", o.Name())
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.tasks = append(o.tasks, t)
	return nil
}

// Dispatch runs the mixed workflow and returns the final folded state, implementing Workflow[S].
func (o *GoroutinesOrchestrator[S]) Dispatch(ctx context.Context, initial S) (S, error) {
	st, _, err := o.DispatchReport(ctx, initial)
	return st, err
}

// DispatchReport runs the mixed workflow and returns the folded state along with slot utilization metrics.
func (o *GoroutinesOrchestrator[S]) DispatchReport(
	ctx context.Context, initial S,
) (S, GoroutinesReport, error) {
	o.mu.RLock()
	name, cfg, tasks := o.name, o.cfg, slices.Clone(o.tasks)
	o.mu.RUnlock()
	started := time.Now()
	if len(tasks) == 0 {
		return initial, GoroutinesReport{Name: name, Status: status.WorkPassed}, nil
	}
	rt, err := newGoroutinesRun(name, cfg, tasks, initial)
	if err != nil {
		return initial, GoroutinesReport{Name: name, Status: status.WorkFailed}, err
	}
	return rt.execute(ctx, started)
}

type goroutineDone[S any] struct {
	outcome GoroutineTaskOutcome[S]
	inline  bool
}

type goroutinesRun[S any] struct {
	name        string
	cfg         GoroutinesConfig[S]
	state       S
	order       []string
	tasks       map[string]GoroutineTask[S]
	declIdx     map[string]int
	states      map[string]status.WorkStatus
	critDepth   map[string]int
	inFlight    map[string]bool
	activeSlots int
	slotPeak    int
	totalDur    time.Duration
	earlyExit   bool
	failedFast  bool
	errs        []error
}

func newGoroutinesRun[S any](
	name string, cfg GoroutinesConfig[S], tasks []GoroutineTask[S], initial S,
) (*goroutinesRun[S], error) {
	r := &goroutinesRun[S]{
		name:     name,
		cfg:      cfg,
		state:    initial,
		tasks:    make(map[string]GoroutineTask[S], len(tasks)),
		declIdx:  make(map[string]int, len(tasks)),
		states:   make(map[string]status.WorkStatus, len(tasks)),
		inFlight: make(map[string]bool, len(tasks)),
	}
	for _, t := range tasks {
		if err := r.addTask(t); err != nil {
			return nil, err
		}
	}
	if err := r.validateGraph(); err != nil {
		return nil, err
	}
	r.refreshDepths()
	return r, nil
}

func (r *goroutinesRun[S]) addTask(t GoroutineTask[S]) error {
	key := strings.TrimSpace(t.Key)
	if key == "" || t.Workflow == nil {
		return fmt.Errorf("goroutines %q: task key and workflow required", r.name)
	}
	if _, dup := r.tasks[key]; dup {
		return fmt.Errorf("goroutines %q: duplicate task %q", r.name, key)
	}
	t.Key = key
	r.declIdx[key] = len(r.order)
	r.order = append(r.order, key)
	r.tasks[key] = t
	r.states[key] = status.WorkPending
	return nil
}

func (r *goroutinesRun[S]) validateGraph() error {
	deps := make(map[string][]string, len(r.tasks))
	for key, t := range r.tasks {
		for _, dep := range t.After {
			if _, ok := r.tasks[dep]; !ok {
				return fmt.Errorf("goroutines %q: task %s depends on unknown %q", r.name, key, dep)
			}
		}
		for _, target := range t.RouteTargets {
			if _, ok := r.tasks[target]; !ok {
				return fmt.Errorf("goroutines %q: task %s routes to unknown %q", r.name, key, target)
			}
		}
		deps[key] = t.After
	}
	return validateStageDAG(deps)
}

func (r *goroutinesRun[S]) refreshDepths() {
	deps := make(map[string][]string, len(r.tasks))
	for key, t := range r.tasks {
		deps[key] = t.After
	}
	r.critDepth = computeCriticalDepths(deps)
}

func (r *goroutinesRun[S]) execute(ctx context.Context, started time.Time) (S, GoroutinesReport, error) {
	runCtx, cancelTimeout := parallelContext(ctx, r.cfg.Timeout)
	defer cancelTimeout()
	execCtx, cancelFail := context.WithCancelCause(runCtx)
	defer cancelFail(nil)
	doneCh := make(chan goroutineDone[S], max(4, len(r.tasks)))
	maxSlots := r.cfg.MaxSlots
	if maxSlots <= 0 {
		maxSlots = max(1, len(r.tasks))
	}
	for {
		r.cascadeBlockedAndSkipped()
		if !r.earlyExit && !r.failedFast && execCtx.Err() == nil {
			r.launchReady(execCtx, doneCh, maxSlots)
		}
		if len(r.inFlight) == 0 {
			break
		}
		ev := <-doneCh
		r.settleCompletion(execCtx, ev, cancelFail)
	}
	return r.finalize(execCtx, started)
}

func (r *goroutinesRun[S]) launchReady(ctx context.Context, doneCh chan<- goroutineDone[S], maxSlots int) {
	for {
		ready := r.readyKeys()
		if len(ready) == 0 {
			return
		}
		launchedOrSkipped := false
		for _, key := range ready {
			t := r.tasks[key]
			if t.Wait.When != nil && !t.Wait.When(r.state) {
				r.markSkipped(key)
				launchedOrSkipped = true
				continue
			}
			if !t.Inline && r.activeSlots >= maxSlots {
				continue
			}
			if r.ownsConflict(t.Owns) {
				continue
			}
			r.startTask(ctx, t, doneCh)
			launchedOrSkipped = true
		}
		if !launchedOrSkipped {
			return
		}
		r.cascadeBlockedAndSkipped()
	}
}

func (r *goroutinesRun[S]) readyKeys() []string {
	var ready []string
	for _, key := range r.order {
		if r.states[key] != status.WorkPending || r.inFlight[key] {
			continue
		}
		if r.waitSatisfied(r.tasks[key]) {
			ready = append(ready, key)
		}
	}
	slices.SortStableFunc(ready, func(a, b string) int {
		ta, tb := r.tasks[a], r.tasks[b]
		if ta.Inline != tb.Inline {
			if ta.Inline {
				return -1
			}
			return 1
		}
		if ta.Priority != tb.Priority {
			return cmp.Compare(tb.Priority, ta.Priority)
		}
		if da, db := r.critDepth[a], r.critDepth[b]; da != db {
			return cmp.Compare(db, da)
		}
		return cmp.Compare(r.declIdx[a], r.declIdx[b])
	})
	return ready
}

func (r *goroutinesRun[S]) waitSatisfied(t GoroutineTask[S]) bool {
	if len(t.After) == 0 {
		return true
	}
	if t.Wait.Mode == WaitAny {
		for _, dep := range t.After {
			if r.states[dep] == status.WorkPassed {
				return true
			}
		}
		return false
	}
	passed := 0
	for _, dep := range t.After {
		st := r.states[dep]
		if st == status.WorkPassed {
			passed++
			continue
		}
		if st == status.WorkSkipped && t.Wait.AllowSkipped {
			continue
		}
		return false
	}
	return passed > 0 || t.Wait.AllowSkipped
}

func (r *goroutinesRun[S]) cascadeBlockedAndSkipped() {
	for {
		changed := false
		for _, key := range r.order {
			if r.states[key] != status.WorkPending || r.inFlight[key] {
				continue
			}
			if r.cannotEverRun(r.tasks[key]) {
				r.markSkipped(key)
				changed = true
			}
		}
		if !changed {
			return
		}
	}
}

func (r *goroutinesRun[S]) cannotEverRun(t GoroutineTask[S]) bool {
	if len(t.After) == 0 {
		return false
	}
	if t.Wait.Mode == WaitAny {
		for _, dep := range t.After {
			st := r.states[dep]
			if st == status.WorkPending || st == status.WorkRunning || st == status.WorkPassed {
				return false
			}
		}
		return true
	}
	for _, dep := range t.After {
		st := r.states[dep]
		if st == status.WorkFailed || st == status.WorkCanceled || (st == status.WorkSkipped && !t.Wait.AllowSkipped) {
			return true
		}
	}
	return false
}

func (r *goroutinesRun[S]) markSkipped(key string) {
	r.states[key] = status.WorkSkipped
}

func (r *goroutinesRun[S]) ownsConflict(owns []string) bool {
	if len(owns) == 0 {
		return false
	}
	for active := range r.inFlight {
		other := r.tasks[active].Owns
		for _, a := range owns {
			for _, b := range other {
				if order.PathsOverlap(a, b) {
					return true
				}
			}
		}
	}
	return false
}

func (r *goroutinesRun[S]) startTask(ctx context.Context, t GoroutineTask[S], doneCh chan<- goroutineDone[S]) {
	r.inFlight[t.Key] = true
	r.states[t.Key] = status.WorkRunning
	if !t.Inline {
		r.activeSlots++
		if r.activeSlots > r.slotPeak {
			r.slotPeak = r.activeSlots
		}
	}
	snap := r.state
	if r.cfg.Clone != nil {
		snap = r.cfg.Clone(r.state)
	}
	go func() {
		out := r.execTask(ctx, t, snap)
		doneCh <- goroutineDone[S]{outcome: out, inline: t.Inline}
	}()
}

func (r *goroutinesRun[S]) execTask(ctx context.Context, t GoroutineTask[S], snap S) GoroutineTaskOutcome[S] {
	if r.cfg.UseContextLimiter && !t.Inline {
		if acquire := LimiterFromContext(ctx); acquire != nil {
			release, err := acquire(ctx)
			if err != nil {
				return GoroutineTaskOutcome[S]{Key: t.Key, Status: status.WorkCanceled, State: snap, Err: err}
			}
			defer release()
		}
	}
	started := time.Now()
	emitStageEvent(ctx, r.name, t.Key, "", "", "", EventStageStart, "", 0, nil)
	next, err := t.Workflow.Dispatch(ctx, snap)
	dur := time.Since(started)
	st := status.WorkPassed
	if errors.Is(err, ErrEarlyExit) {
		err = nil
		next = snap
	} else if err != nil {
		st = status.WorkFailed
		if errors.Is(err, context.Canceled) {
			st = status.WorkCanceled
		}
	}
	emitStageEvent(ctx, r.name, t.Key, "", "", "", EventStageComplete, st, float64(dur)/float64(time.Millisecond), err)
	return GoroutineTaskOutcome[S]{Key: t.Key, Status: st, State: next, Duration: dur, Err: err}
}

func (r *goroutinesRun[S]) settleCompletion(
	ctx context.Context, ev goroutineDone[S], cancelFail context.CancelCauseFunc,
) {
	out := ev.outcome
	delete(r.inFlight, out.Key)
	if !ev.inline {
		r.activeSlots--
	}
	r.states[out.Key] = out.Status
	r.totalDur += out.Duration
	if out.Err != nil {
		r.errs = append(r.errs, fmt.Errorf("task %s: %w", out.Key, out.Err))
		if r.cfg.Policy == ParallelFailFast {
			r.failedFast = true
			cancelFail(out.Err)
		}
		return
	}
	if err := r.foldOutcome(ctx, out); err != nil {
		r.errs = append(r.errs, err)
		if r.cfg.Policy == ParallelFailFast {
			r.failedFast = true
			cancelFail(err)
		}
		return
	}
	r.applyRoute(ctx, r.tasks[out.Key], out)
}

func (r *goroutinesRun[S]) foldOutcome(ctx context.Context, out GoroutineTaskOutcome[S]) error {
	if r.cfg.Merge != nil {
		merged, err := r.cfg.Merge(ctx, r.state, out)
		if err != nil {
			return fmt.Errorf("goroutines %q merge %s: %w", r.name, out.Key, err)
		}
		r.state = merged
		return nil
	}
	r.state = out.State
	return nil
}

func (r *goroutinesRun[S]) applyRoute(ctx context.Context, t GoroutineTask[S], out GoroutineTaskOutcome[S]) {
	if t.Route == nil {
		return
	}
	dec, err := t.Route(ctx, r.state, out.State)
	if err != nil {
		r.errs = append(r.errs, fmt.Errorf("task %s route: %w", t.Key, err))
		return
	}
	if dec.EarlyExit {
		r.earlyExit = true
	}
	if len(dec.Next) > 0 && len(t.RouteTargets) > 0 {
		for _, target := range t.RouteTargets {
			if !slices.Contains(dec.Next, target) && r.states[target] == status.WorkPending {
				r.markSkipped(target)
			}
		}
	}
	for _, skipKey := range dec.Skip {
		if r.states[skipKey] == status.WorkPending {
			r.markSkipped(skipKey)
		}
	}
	if len(dec.Spawn) > 0 {
		r.spawnTasks(dec.Spawn)
	}
}

func (r *goroutinesRun[S]) spawnTasks(spawned []GoroutineTask[S]) {
	for _, nt := range spawned {
		if err := r.addTask(nt); err != nil {
			r.errs = append(r.errs, err)
			return
		}
	}
	if err := r.validateGraph(); err != nil {
		r.errs = append(r.errs, err)
		return
	}
	r.refreshDepths()
}

func (r *goroutinesRun[S]) finalize(ctx context.Context, started time.Time) (S, GoroutinesReport, error) {
	rep := GoroutinesReport{
		Name:              r.name,
		Status:            status.WorkPassed,
		TasksTotal:        len(r.order),
		SlotPeak:          r.slotPeak,
		WallDuration:      time.Since(started),
		TotalTaskDuration: r.totalDur,
	}
	for _, key := range r.order {
		switch r.states[key] {
		case status.WorkPassed:
			rep.TasksPassed++
		case status.WorkSkipped, status.WorkPending:
			rep.TasksSkipped++
		default:
			rep.TasksFailed++
		}
	}
	if err := ctx.Err(); err != nil && !r.failedFast {
		rep.Status = status.WorkCanceled
		return r.state, rep, errors.Join(append(r.errs, err)...)
	}
	if len(r.errs) > 0 {
		if r.cfg.Policy == ParallelBestEffort && rep.TasksPassed > 0 {
			return r.state, rep, nil
		}
		rep.Status = status.WorkFailed
		return r.state, rep, errors.Join(r.errs...)
	}
	return r.state, rep, nil
}
