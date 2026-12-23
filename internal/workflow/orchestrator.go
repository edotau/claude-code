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

// Workflow is implemented by Loop, Goroutines, Parallel, ConcurrentAgent, SubWorkflow, and adapted skilldoc Engines.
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
	next := state
	_, err := guarded(func() (struct{}, error) {
		var err error
		next, err = w.fn(ctx, state)
		return struct{}{}, err
	})
	return next, err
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

// GoroutineTask is one keyed node in GoroutinesOrchestrator; After orders deps and Owns/Reads coordinate path locks.
type GoroutineTask[S any] struct {
	Key        string
	After      []string
	Owns       []string
	Reads      []string
	ReadOnly   bool
	Trigger    TriggerRule
	Quorum     int
	Weight     int
	Pool       string
	RaceGroup  string
	FirstK     int
	Retries    int
	RetryDelay time.Duration
	When       func(S) bool
	Workflow   Workflow[S]
}

// TaskFunc builds a keyed GoroutineTask from a StageFunc and optional upstream After keys.
func TaskFunc[S any](key string, fn StageFunc[S], after ...string) GoroutineTask[S] {
	k := strings.TrimSpace(key)
	return GoroutineTask[S]{Key: k, After: slices.Clone(after), Workflow: FuncWorkflow(k, fn)}
}

// TaskWorkflow adapts any Workflow[S] as a keyed node in a GoroutinesOrchestrator.
func TaskWorkflow[S any](key string, wf Workflow[S], after ...string) GoroutineTask[S] {
	k := strings.TrimSpace(key)
	if k == "" && wf != nil {
		k = strings.TrimSpace(wf.Name())
	}
	return GoroutineTask[S]{Key: k, After: slices.Clone(after), Workflow: wf}
}

// GoroutineTaskResult records one GoroutineTask's outcome, duration, and terminal work status.
type GoroutineTaskResult[S any] struct {
	Index    int
	Key      string
	Status   status.WorkStatus
	State    S
	Attempts int
	Duration time.Duration
	Err      error
}

// GoroutinesConfig controls failure policy, bounded slot concurrency, bulkheads, state isolation, and hooks.
type GoroutinesConfig[S any] struct {
	Policy            ParallelPolicy
	MinConcurrency    int
	Concurrency       int
	MaxConcurrency    int
	PoolLimits        map[string]int
	Cooldown          time.Duration
	Timeout           time.Duration
	UseContextLimiter bool
	ClassifyErr       func(error) parallel.Outcome
	Clone             func(S) S
	Fold              func(live S, done GoroutineTaskResult[S]) (S, error)
	AfterTask         func(ctx context.Context, res GoroutineTaskResult[S])
}

// GoroutinesOrchestrator schedules tasks concurrently without wave barriers once After deps and Owns locks clear.
type GoroutinesOrchestrator[S any] struct {
	name      string
	cfg       GoroutinesConfig[S]
	tasks     []GoroutineTask[S]
	topo      *dagTopology
	lastStats *parallel.AdaptiveStats
	mu        sync.RWMutex
}

// NewGoroutinesOrchestrator creates a reusable in-process barrier-free slot-filling goroutines workflow.
func NewGoroutinesOrchestrator[S any](
	name string, cfg GoroutinesConfig[S], tasks ...GoroutineTask[S],
) *GoroutinesOrchestrator[S] {
	if cfg.Policy == "" {
		cfg.Policy = ParallelAllMustPass
	}
	n := cmp.Or(strings.TrimSpace(name), "goroutines")
	cloned := slices.Clone(tasks)
	topo, _ := buildDAGTopology(n, cloned)
	return &GoroutinesOrchestrator[S]{
		name:  n,
		cfg:   cfg,
		tasks: cloned,
		topo:  topo,
	}
}

// Name returns the orchestrator's identifier, implementing Workflow[S].
func (o *GoroutinesOrchestrator[S]) Name() string {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.name
}

// RegisterTask appends one keyed task node to o.
func (o *GoroutinesOrchestrator[S]) RegisterTask(t GoroutineTask[S]) error {
	if t.Workflow == nil {
		return fmt.Errorf("goroutines orchestrator: nil workflow for task %q", t.Key)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.tasks = append(o.tasks, t)
	o.topo = nil
	return nil
}

// Stop clears registered tasks so the orchestrator can be disposed or repopulated cleanly.
func (o *GoroutinesOrchestrator[S]) Stop() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.tasks = nil
	o.topo = nil
}

// Dispatch runs ready tasks concurrently across bounded goroutines, prioritizing longest critical-path depth.
func (o *GoroutinesOrchestrator[S]) Dispatch(ctx context.Context, initial S) (S, error) {
	out, _, _, _, err := o.dispatchResults(ctx, initial, false)
	return out, err
}

// AdaptiveStats returns the latest adaptive concurrency snapshot when MaxConcurrency > Concurrency was active.
func (o *GoroutinesOrchestrator[S]) AdaptiveStats() (parallel.AdaptiveStats, bool) {
	o.mu.RLock()
	st := o.lastStats
	o.mu.RUnlock()
	if st == nil {
		return parallel.AdaptiveStats{}, false
	}
	return *st, true
}

func (o *GoroutinesOrchestrator[S]) dispatchResults(
	ctx context.Context, initial S, keepResults bool,
) (S, []GoroutineTaskResult[S], *dagTopology, int, error) {
	topo, name, cfg, tasks, err := o.snapshot()
	if err != nil {
		return initial, nil, nil, 0, err
	}
	if err := ctx.Err(); err != nil {
		return initial, nil, topo, 0, err
	}
	runCtx, cancel := parallelContext(ctx, cfg.Timeout)
	defer cancel()
	fanCtx, cancelFail := context.WithCancelCause(runCtx)
	defer cancelFail(nil)
	ex := newDAGExec(name, cfg, topo, tasks, initial, keepResults, fanCtx, cancelFail)
	defer ex.race.close()
	for {
		if done, inline := ex.schedule(); inline {
			ex.settle(done)
			continue
		}
		if ex.running == 0 {
			break
		}
		ex.settle(<-ex.doneCh)
	}
	if ex.adaptive != nil {
		snap := ex.adaptive.Stats()
		o.mu.Lock()
		o.lastStats = &snap
		o.mu.Unlock()
	}
	out, runErr := ex.finish()
	return out, ex.settled, topo, ex.raceCanceled, runErr
}

func newDAGExec[S any](
	name string, cfg GoroutinesConfig[S], topo *dagTopology, tasks []GoroutineTask[S],
	initial S, keepResults bool, fanCtx context.Context, cancelFail context.CancelCauseFunc,
) *dagExec[S] {
	limit := cfg.Concurrency
	if limit <= 0 {
		limit = len(tasks)
	}
	maxLimit := max(limit, cfg.MaxConcurrency)
	bufCap := min(maxLimit, len(tasks))
	var adaptive *parallel.AdaptiveLimiter
	if cfg.MaxConcurrency > limit {
		minLimit := min(limit, max(1, cmp.Or(cfg.MinConcurrency, min(2, limit))))
		adaptive = parallel.NewAdaptiveLimiter(parallel.AdaptiveConfig{
			Min: minLimit, Initial: limit, Max: cfg.MaxConcurrency, Cooldown: cfg.Cooldown,
		})
	}
	ex := &dagExec[S]{
		name: name, cfg: cfg, tasks: tasks, topo: topo, live: initial, limit: limit, adaptive: adaptive,
		race: newRaceCoordinator(fanCtx, tasks), pools: newPoolTracker(cfg.PoolLimits),
		end: topo.initialEnd, states: make([]uint8, len(tasks)), readyBuf: make([]int, 0, bufCap),
		pending: len(tasks), fanCtx: fanCtx, cancelFail: cancelFail,
	}
	if ex.race != nil {
		ex.end = len(tasks)
	}
	if keepResults {
		ex.settled = make([]GoroutineTaskResult[S], 0, len(tasks))
	}
	return ex
}

func (o *GoroutinesOrchestrator[S]) snapshot() (*dagTopology, string, GoroutinesConfig[S], []GoroutineTask[S], error) {
	o.mu.RLock()
	name, cfg, tasks, topo := o.name, o.cfg, o.tasks, o.topo
	o.mu.RUnlock()
	if topo != nil {
		return topo, name, cfg, tasks, nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.topo == nil {
		built, err := buildDAGTopology(o.name, o.tasks)
		if err != nil {
			return nil, o.name, o.cfg, nil, err
		}
		o.topo = built
	}
	return o.topo, o.name, o.cfg, slices.Clone(o.tasks), nil
}

type dagTopology struct {
	keys        []string
	triggers    []TriggerRule
	parents     [][]int
	children    [][]int
	order       []int
	initialEnd  int
	childEnd    []int
	conditional bool
}

func buildDAGTopology[S any](name string, tasks []GoroutineTask[S]) (*dagTopology, error) {
	if len(tasks) == 0 {
		return nil, fmt.Errorf("goroutines orchestrator %q: no tasks defined", name)
	}
	keys := make([]string, len(tasks))
	triggers := make([]TriggerRule, len(tasks))
	byKey := make(map[string]int, len(tasks))
	for i, t := range tasks {
		if t.Workflow == nil {
			return nil, fmt.Errorf("goroutines orchestrator %q: nil workflow at task %d", name, i)
		}
		norm, err := ParseTriggerRule(string(t.Trigger))
		if err != nil {
			return nil, fmt.Errorf("goroutines orchestrator %q: task %d: %w", name, i, err)
		}
		triggers[i] = norm
		k := cmp.Or(strings.TrimSpace(t.Key), strings.TrimSpace(t.Workflow.Name()), fmt.Sprintf("task-%d", i+1))
		if _, dup := byKey[k]; dup {
			return nil, fmt.Errorf("goroutines orchestrator %q: duplicate task key %q", name, k)
		}
		keys[i], byKey[k] = k, i
	}
	label := fmt.Sprintf("goroutines orchestrator %q", name)
	parents, children, err := linkDAGIndices(label, keys, byKey, func(i int) []string { return tasks[i].After })
	if err != nil {
		return nil, err
	}
	weights := make([]int, len(tasks))
	conditional := false
	for i, t := range tasks {
		conditional = conditional || t.When != nil || triggers[i] != TriggerNoneFailed || t.RaceGroup != ""
		weights[i] = max(1, t.Weight)
	}
	depths, err := computeWeightedDepths(label, children, weights)
	if err != nil {
		return nil, err
	}
	topo := &dagTopology{
		keys: keys, triggers: triggers, parents: parents, children: children,
		conditional: conditional, order: orderByDepth(depths),
	}
	topo.indexChildren(weights)
	return topo, nil
}

// indexChildren bounds scans by the last root or child of a settled task, reusing the weight scratch space.
func (t *dagTopology) indexChildren(scratch []int) {
	clear(scratch)
	t.childEnd = scratch
	for pos, idx := range t.order {
		if len(t.parents[idx]) == 0 || t.triggers[idx] == TriggerQuorum {
			t.initialEnd = pos + 1
		}
		for _, parent := range t.parents[idx] {
			t.childEnd[parent] = pos + 1
		}
	}
}

func linkDAGIndices(
	label string, keys []string, byKey map[string]int, afterOf func(int) []string,
) ([][]int, [][]int, error) {
	parents := make([][]int, len(keys))
	children := make([][]int, len(keys))
	for i, k := range keys {
		for _, raw := range afterOf(i) {
			dep := strings.TrimSpace(raw)
			if dep == "" {
				continue
			}
			pIdx, ok := byKey[dep]
			if !ok || pIdx == i {
				return nil, nil, fmt.Errorf("%s: task %s references invalid dependency %q", label, k, dep)
			}
			if !slices.Contains(parents[i], pIdx) {
				parents[i] = append(parents[i], pIdx)
				children[pIdx] = append(children[pIdx], i)
			}
		}
	}
	return parents, children, nil
}

// computeIndexedDepths validates acyclicity and returns longest downstream path length (1 for sinks) per node.
func computeIndexedDepths(label string, children [][]int) ([]int, error) {
	return computeWeightedDepths(label, children, nil)
}

// cycleError names a node on a dependency cycle by its index; a caller that has the keys names it.
type cycleError struct {
	label string
	node  int
}

func (e *cycleError) Error() string { return e.label + ": dependency cycle detected" }

func computeWeightedDepths(label string, children [][]int, weights []int) ([]int, error) {
	depths := make([]int, len(children))
	color := make([]uint8, len(children))
	var visit func(int) (int, error)
	visit = func(u int) (int, error) {
		if color[u] == 1 {
			return 0, &cycleError{label: label, node: u}
		}
		if color[u] == 2 {
			return depths[u], nil
		}
		color[u] = 1
		w := 1
		if u < len(weights) && weights[u] > 1 {
			w = weights[u]
		}
		best := w
		for _, v := range children[u] {
			d, err := visit(v)
			if err != nil {
				return 0, err
			}
			best = max(best, w+d)
		}
		color[u] = 2
		depths[u] = best
		return best, nil
	}
	for i := range children {
		if _, err := visit(i); err != nil {
			return nil, err
		}
	}
	return depths, nil
}

func orderByDepth(depths []int) []int {
	order := make([]int, len(depths))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		return cmp.Or(cmp.Compare(depths[b], depths[a]), cmp.Compare(a, b))
	})
	return order
}

const (
	nodePending uint8 = iota
	nodeRunning
	nodePassed
	nodeSkipped
	nodeFailed
	nodeBlocked
	nodeCanceled
)

type dagTaskDone[S any] struct {
	res   GoroutineTaskResult[S]
	early bool
}

type dagExec[S any] struct {
	name         string
	cfg          GoroutinesConfig[S]
	tasks        []GoroutineTask[S]
	topo         *dagTopology
	live         S
	states       []uint8
	readyBuf     []int
	start, end   int
	pending      int
	settled      []GoroutineTaskResult[S]
	running      int
	limit        int
	adaptive     *parallel.AdaptiveLimiter
	race         *raceCoordinator
	pools        *poolTracker
	raceCanceled int
	halted       bool
	succeeded    int
	errs         []error
	doneCh       chan dagTaskDone[S]
	fanCtx       context.Context
	cancelFail   context.CancelCauseFunc
}

// schedule skips the nonpending prefix and exposes children on settlement, even for skipped and blocked parents.
func (e *dagExec[S]) schedule() (dagTaskDone[S], bool) {
	for {
		progressed := false
		e.readyBuf = e.readyBuf[:0]
		canStop := !e.topo.conditional && len(e.errs) == 0
		if e.fanCtx.Err() != nil {
			canStop = false
			e.end = len(e.states)
		}
		for e.start < e.end && e.states[e.topo.order[e.start]] != nodePending {
			e.start++
		}
		for pos := e.start; pos < e.end; pos++ {
			idx := e.topo.order[pos]
			if e.states[idx] != nodePending {
				continue
			}
			if e.stepPending(idx) {
				progressed = true
			} else if canStop && len(e.readyBuf)+e.running >= e.currentLimit() {
				break
			}
		}
		if progressed {
			continue
		}
		if e.running == 0 && len(e.readyBuf) == 1 {
			idx := e.readyBuf[0]
			in := e.beginTask(idx)
			return e.executeTask(idx, in), true
		}
		for _, idx := range e.readyBuf {
			e.launchTask(idx)
		}
		return dagTaskDone[S]{}, false
	}
}

func (e *dagExec[S]) stepPending(idx int) bool {
	if e.halted || e.fanCtx.Err() != nil {
		e.settleTerminal(idx, nodeCanceled, status.WorkCanceled)
		return true
	}
	task := e.tasks[idx]
	if e.race != nil && e.race.isSettled(task.RaceGroup) {
		e.raceCanceled++
		e.skipTask(idx)
		return true
	}
	switch evalTriggerQuorum(e.topo.triggers[idx], task.Quorum, e.topo.parents[idx], e.states) {
	case triggerWait:
		return false
	case triggerSkip:
		e.skipTask(idx)
		return true
	case triggerBlock:
		e.settleTerminal(idx, nodeBlocked, status.WorkBlocked)
		return true
	}
	if e.ownsLocked(idx, e.readyBuf) {
		return false
	}
	if task.When != nil && !task.When(e.live) {
		e.skipTask(idx)
		return true
	}
	if e.running+len(e.readyBuf) < e.currentLimit() && poolAllows(e.pools, task.Pool, e.tasks, e.states, e.readyBuf) {
		e.readyBuf = append(e.readyBuf, idx)
	}
	return false
}

func (e *dagExec[S]) currentLimit() int {
	if e.adaptive != nil {
		return e.adaptive.Limit()
	}
	return e.limit
}

// ExclusiveLockPrefix marks named mutex keys in Owns so even read-only tasks serialize on shared locks.
const ExclusiveLockPrefix = "lock:"

func hasExclusiveLock(paths []string) bool {
	for _, p := range paths {
		if strings.HasPrefix(p, ExclusiveLockPrefix) {
			return true
		}
	}
	return false
}

func (e *dagExec[S]) ownsLocked(idx int, staged []int) bool {
	cand := e.tasks[idx]
	writes := (!cand.ReadOnly && len(cand.Owns) > 0) || hasExclusiveLock(cand.Owns)
	if !writes && len(cand.Reads) == 0 {
		return false
	}
	return hasActiveConflict(e.states, staged, func(otherIdx int) bool {
		return e.conflicts(otherIdx, cand)
	})
}

func hasActiveConflict(states []uint8, staged []int, conflict func(int) bool) bool {
	for i, st := range states {
		if st == nodeRunning && conflict(i) {
			return true
		}
	}
	return slices.ContainsFunc(staged, conflict)
}

func (e *dagExec[S]) conflicts(otherIdx int, cand GoroutineTask[S]) bool {
	other := e.tasks[otherIdx]
	candWrites := (!cand.ReadOnly && len(cand.Owns) > 0) || hasExclusiveLock(cand.Owns)
	otherWrites := (!other.ReadOnly && len(other.Owns) > 0) || hasExclusiveLock(other.Owns)
	if candWrites && otherWrites && ownsOverlap(other.Owns, cand.Owns) {
		return true
	}
	if candWrites && len(other.Reads) > 0 && ownsOverlap(other.Reads, cand.Owns) {
		return true
	}
	return otherWrites && len(cand.Reads) > 0 && ownsOverlap(other.Owns, cand.Reads)
}

func ownsOverlap(a, b []string) bool {
	for _, first := range a {
		for _, second := range b {
			if PathsOverlap(first, second) {
				return true
			}
		}
	}
	return false
}

func (e *dagExec[S]) skipTask(idx int) {
	e.settleTerminal(idx, nodeSkipped, status.WorkSkipped)
}

func (e *dagExec[S]) settleTerminal(idx int, nodeState uint8, workState status.WorkStatus) {
	key := e.topo.keys[idx]
	e.pending--
	e.states[idx] = nodeState
	e.end = max(e.end, e.topo.childEnd[idx])
	emitStageEvent(e.fanCtx, e.name, key, "", "", "", EventStageComplete, workState, 0, nil)
	res := GoroutineTaskResult[S]{Index: idx, Key: key, Status: workState, State: e.live}
	if e.settled != nil {
		e.settled = append(e.settled, res)
	}
	if e.cfg.AfterTask != nil {
		e.cfg.AfterTask(e.fanCtx, res)
	}
}

func (e *dagExec[S]) beginTask(idx int) S {
	in := e.live
	if e.cfg.Clone != nil {
		in = e.cfg.Clone(in)
	}
	e.states[idx] = nodeRunning
	e.pending--
	e.running++
	return in
}

func (e *dagExec[S]) launchTask(idx int) {
	if e.doneCh == nil {
		e.doneCh = make(chan dagTaskDone[S], cap(e.readyBuf))
	}
	in := e.beginTask(idx)
	go func() {
		e.doneCh <- e.executeTask(idx, in)
	}()
}

func (e *dagExec[S]) executeTask(idx int, in S) dagTaskDone[S] {
	task, key := &e.tasks[idx], e.topo.keys[idx]
	ctx := e.race.contextFor(e.fanCtx, task.RaceGroup)
	res := GoroutineTaskResult[S]{Index: idx, Key: key, State: in}
	if err := ctx.Err(); err != nil {
		res.Status, res.Err = status.WorkCanceled, err
		return dagTaskDone[S]{res: res}
	}
	if e.cfg.UseContextLimiter {
		if acquire := LimiterFromContext(ctx); acquire != nil {
			release, err := acquire(ctx)
			if err != nil {
				res.Status, res.Err = status.WorkCanceled, err
				return dagTaskDone[S]{res: res}
			}
			defer release()
		}
	}
	started := time.Now()
	emitStageEvent(ctx, e.name, key, "", "", "", EventStageStart, "", 0, nil)
	out, attempts, err := runWithRetries(ctx, task.Retries, task.RetryDelay, func() (S, error) {
		return task.Workflow.Dispatch(ctx, in)
	})
	res.State, res.Attempts, res.Duration = out, attempts, time.Since(started)
	early := errors.Is(err, ErrEarlyExit)
	if early {
		err = nil
	}
	res.Err = err
	res.Status = status.WorkPassed
	if err != nil {
		res.Status = status.WorkFailed
	}
	emitStageEvent(ctx, e.name, key, "", "", "", EventStageComplete, res.Status, float64(res.Duration)/float64(time.Millisecond), err)
	return dagTaskDone[S]{res: res, early: early}
}

func (e *dagExec[S]) settle(done dagTaskDone[S]) {
	e.end = max(e.end, e.topo.childEnd[done.res.Index])
	prevRunning := e.running
	e.running--
	res := done.res
	group := e.tasks[res.Index].RaceGroup
	raceLost := e.race.lostRace(group, res.Err)
	if raceLost {
		res.Err, res.Status = nil, status.WorkSkipped
		e.raceCanceled++
	}
	e.observeAdaptive(res, prevRunning)
	if res.Err == nil && !raceLost {
		e.race.recordWin(group)
		if e.cfg.Fold != nil {
			folded, fErr := e.cfg.Fold(e.live, res)
			if fErr != nil {
				res.Err, res.Status = fmt.Errorf("fold: %w", fErr), status.WorkFailed
			} else {
				e.live = folded
			}
		} else {
			e.live = res.State
		}
	}
	e.recordSettledState(res, raceLost, done.early)
}

func (e *dagExec[S]) recordSettledState(res GoroutineTaskResult[S], raceLost, early bool) {
	switch {
	case raceLost:
		e.states[res.Index] = nodeSkipped
	case res.Err == nil:
		e.states[res.Index] = nodePassed
		e.succeeded++
	default:
		e.states[res.Index] = nodeFailed
		e.errs = append(e.errs, fmt.Errorf("goroutines task %s: %w", res.Key, res.Err))
	}
	if e.settled != nil {
		e.settled = append(e.settled, res)
	}
	if e.cfg.AfterTask != nil {
		e.cfg.AfterTask(e.fanCtx, res)
	}
	if res.Err == nil && early {
		e.halted = true
		e.markPending(nodeSkipped, status.WorkSkipped)
	} else if res.Err != nil && e.cfg.Policy == ParallelFailFast {
		e.halted = true
		e.cancelFail(res.Err)
		e.markPending(nodeCanceled, status.WorkCanceled)
	}
}

func (e *dagExec[S]) observeAdaptive(res GoroutineTaskResult[S], prevRunning int) {
	if e.adaptive == nil {
		return
	}
	outcome := classifyDAGOutcome(e.cfg.ClassifyErr, res)
	e.adaptive.Observe(res.Duration, prevRunning, e.pending, outcome)
}

func classifyDAGOutcome[S any](fn func(error) parallel.Outcome, res GoroutineTaskResult[S]) parallel.Outcome {
	if res.Status == status.WorkCanceled || errors.Is(res.Err, context.Canceled) {
		return parallel.OutcomeIgnore
	}
	if fn != nil {
		return fn(res.Err)
	}
	if res.Err == nil {
		return parallel.OutcomeOK
	}
	if errors.Is(res.Err, context.DeadlineExceeded) {
		return parallel.OutcomeThrottle
	}
	lower := strings.ToLower(res.Err.Error())
	if strings.Contains(lower, "429") || strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "too many requests") || strings.Contains(lower, "throttl") {
		return parallel.OutcomeThrottle
	}
	return parallel.OutcomeError
}

func (e *dagExec[S]) markPending(nodeState uint8, workState status.WorkStatus) {
	for i, cur := range e.states {
		if cur == nodePending {
			e.settleTerminal(i, nodeState, workState)
		}
	}
}

func walkPendingSubtree(children [][]int, states []uint8, root int, visit func(int)) {
	for _, child := range children[root] {
		if states[child] == nodePending {
			visit(child)
			walkPendingSubtree(children, states, child, visit)
		}
	}
}

func (e *dagExec[S]) finish() (S, error) {
	if len(e.errs) == 0 {
		if !slices.Contains(e.states, nodeCanceled) {
			return e.live, nil
		}
		return e.live, context.Cause(e.fanCtx)
	}
	if e.cfg.Policy == ParallelBestEffort && e.succeeded > 0 {
		return e.live, nil
	}
	return e.live, errors.Join(e.errs...)
}

// ParallelBranch is one concurrent lane inside ParallelOrchestrator: either a single job or a nested Workflow[S].
type ParallelBranch[S any] struct {
	Name     string
	Workflow Workflow[S]
}

// BranchFunc builds a single-job parallel branch from a StageFunc.
func BranchFunc[S any](name string, fn StageFunc[S]) ParallelBranch[S] {
	return ParallelBranch[S]{Name: strings.TrimSpace(name), Workflow: FuncWorkflow(name, fn)}
}

// BranchGoroutines builds a parallel lane whose own work is an in-process barrier-free goroutines DAG.
func BranchGoroutines[S any](name string, cfg GoroutinesConfig[S], tasks ...GoroutineTask[S]) ParallelBranch[S] {
	return ParallelBranch[S]{Name: strings.TrimSpace(name), Workflow: NewGoroutinesOrchestrator(name, cfg, tasks...)}
}

// BranchWorkflow adapts any Workflow[S] (SubWorkflow, Loop, Goroutines, Parallel, or ConcurrentAgent) as a branch.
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

// ParallelOrchestrator runs single jobs or nested workflows concurrently and folds results in plan order.
type ParallelOrchestrator[S any] struct {
	name     string
	cfg      ParallelConfig[S]
	branches []ParallelBranch[S]
	mu       sync.RWMutex
}

// NewParallelOrchestrator creates a reusable parallel workflow supporting single jobs and nested workflow branches.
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
			errs = append(errs, fmt.Errorf("parallel orchestrator %q merge: %w", name, mErr))
			return merged, errors.Join(errs...)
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
