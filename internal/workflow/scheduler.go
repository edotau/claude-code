package workflow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// Executor aliases subagents.StepExecutor as the dispatch boundary; implementations honor cancellation.
type Executor = subagents.StepExecutor

// RunOrder executes one scheduled order and returns its completion outcome.
type RunOrder func(context.Context, subagents.Order, subagents.Trace) (subagents.Completion, error)

// Scheduler executes ready orders concurrently, bounding every active order globally.
type Scheduler struct {
	Store        *RunStore
	RunOrder     RunOrder
	PrepareOrder func(context.Context, subagents.Order, []ids.OrderKey) (subagents.Order, bool, error)
	Concurrency  int
	Gates        map[ids.GateKey]status.GateStatus
	Land         func(context.Context, subagents.Order, subagents.Completion) error
}

type scheduling struct {
	scheduler *Scheduler
	run       subagents.Run
	graph     *OrderDAG
	snapshot  RunStatus
	mu        sync.Mutex
	live      map[ids.OrderKey]status.WorkStatus
	widened   map[ids.OrderKey][]string
	parked    map[ids.OrderKey]*parkedOrder
}

// Run acquires run-level ownership. A live holder is returned as status, without stealing or launching work.
func (s *Scheduler) Run(ctx context.Context, run subagents.Run) (out RunStatus, err error) {
	d, err := s.prepare(run)
	if err != nil {
		return out, err
	}
	owner, err := CurrentRunner()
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
	waves, err := d.Waves()
	if err != nil {
		return out, err
	}
	run.Waves, run.Edges = waves, d.Edges()
	if err := s.Store.SaveDefinition(run); err != nil {
		return out, err
	}
	rt := &scheduling{scheduler: s, run: run, graph: d, snapshot: out}
	err = rt.execute(ctx)
	return out, err
}

func (s *Scheduler) prepare(run subagents.Run) (*OrderDAG, error) {
	if s.Store == nil || s.RunOrder == nil {
		return nil, errors.New("scheduler: store and run order callback required")
	}
	if s.Store.run != run.ID {
		return nil, errors.New("scheduler: store belongs to another run")
	}
	return NewOrderDAG(run.Orders, run.Edges...)
}

func loadJoined(s *RunStore, previous error) (RunStatus, error) {
	out, err := s.Load()
	return out, errors.Join(previous, err)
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
	r.live = states
	inFlight := map[ids.OrderKey]bool{}
	limit := max(1, min(r.scheduler.Concurrency, len(r.run.Orders)))
	doneCh := make(chan orderDone, limit)
	var errs []error
	for {
		if ctx.Err() == nil && len(inFlight) < limit {
			r.fill(ctx, states, inFlight, limit, doneCh)
		}
		if len(inFlight) == 0 {
			break
		}
		ev := <-doneCh
		delete(inFlight, ev.key)
		r.setLive(ev.key, ev.state)
		if ev.err != nil {
			errs = append(errs, ev.err)
		}
	}
	return errs
}

func (r *scheduling) fill(
	ctx context.Context, states map[ids.OrderKey]status.WorkStatus, inFlight map[ids.OrderKey]bool, limit int, doneCh chan<- orderDone,
) {
	launch := func(key ids.OrderKey, run func() (status.WorkStatus, error)) {
		inFlight[key] = true
		r.setLive(key, status.WorkRunning)
		go func() {
			st, err := run()
			doneCh <- orderDone{key: key, state: st, err: err}
		}()
	}
	for _, p := range r.releaseParked(inFlight, limit-len(inFlight)) {
		launch(p.order.Key, func() (status.WorkStatus, error) { return r.rerunParked(ctx, p) })
	}
	for _, o := range r.readyOrdersFor(states, inFlight) {
		if len(inFlight) == limit {
			break
		}
		launch(o.Key, func() (status.WorkStatus, error) { return r.runOrder(ctx, o) })
	}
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
		if !selected[o.Key] && !inFlight[o.Key] && states[o.Key] == status.WorkRunning && !r.isParked(o.Key) {
			out = append(out, o)
		}
	}
	return out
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

func (r *scheduling) orderTrace(key ids.OrderKey) subagents.Trace {
	t := subagents.Trace{Run: r.run.ID, Order: r.run.ID.Order(key)}
	if r.run.Plan.IsValid() {
		t.Owner = r.run.Plan.Task(key)
	}
	return t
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
				t := r.orderTrace(o.Key)
				why := "dep-failed"
				if states[dep] == status.WorkCanceled {
					why = "dep-canceled"
				}
				if err := r.record(t, "order", status.WorkSkipped, nil, why); err != nil {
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
	t := r.orderTrace(o.Key)
	t.Lane = o.Lane
	if err := r.start(t, "order"); err != nil {
		return status.WorkStopped, err
	}
	o, state, finished, err := r.prepareOrder(ctx, t, o, r.graph.deps[o.Key])
	if finished {
		return state, err
	}
	return r.execOrder(ctx, t, o, true)
}

func (r *scheduling) rerunParked(ctx context.Context, p *parkedOrder) (status.WorkStatus, error) {
	o := p.order
	t := r.orderTrace(o.Key)
	t.Lane = o.Lane
	if err := r.record(t, "order", status.WorkRunning, nil, "widened owns: "+strings.Join(p.paths, ", ")); err != nil {
		return status.WorkStopped, err
	}
	o, state, finished, err := r.prepareOrder(ctx, t, o, p.deps)
	if finished {
		return state, err
	}
	return r.execOrder(ctx, t, o, false)
}

func (r *scheduling) prepareOrder(
	ctx context.Context, t subagents.Trace, o subagents.Order, deps []ids.OrderKey,
) (subagents.Order, status.WorkStatus, bool, error) {
	prepare := r.scheduler.PrepareOrder
	if prepare == nil || ctx.Err() != nil {
		return o, "", false, nil
	}
	prepared, recovered, err := prepare(ctx, o, deps)
	if err != nil {
		state := status.WorkFailed
		if ctx.Err() != nil {
			state = status.WorkCanceled
		}
		return o, state, true, errors.Join(err, r.record(t, "order", state, nil, err.Error()))
	}
	if recovered {
		return o, status.WorkPassed, true, r.record(t, "order", status.WorkPassed, nil, "reconciled delivery")
	}
	return prepared, "", false, nil
}

func (r *scheduling) execOrder(ctx context.Context, t subagents.Trace, o subagents.Order, mayWiden bool) (status.WorkStatus, error) {
	if err := ctx.Err(); err != nil {
		return status.WorkCanceled, errors.Join(err, r.record(t, "order", status.WorkCanceled, nil, ""))
	}
	c, err := r.dispatch(ctx, o, t)
	if !mayWiden {
		return r.settle(ctx, t, o, c, err)
	}
	widened, owners, ok := r.widen(o, c, err)
	if !ok {
		return r.settle(ctx, t, o, c, err)
	}
	paths := strings.Join(c.Handback.NeedsOwns, ", ")
	why := orderWhy(status.WorkStopped, c, nil)
	if len(owners) > 0 {
		why = fmt.Sprintf("waiting on %v for owns: %s", owners, paths)
	}
	if err := r.record(t, "order", status.WorkStopped, nil, why); err != nil {
		return status.WorkStopped, err
	}
	if len(owners) > 0 {
		return status.WorkRunning, nil
	}
	if err := r.record(t, "order", status.WorkRunning, nil, "widened owns: "+paths); err != nil {
		return status.WorkStopped, err
	}
	widened, state, finished, err := r.prepareOrder(ctx, t, widened, r.graph.deps[o.Key])
	if finished {
		return state, err
	}
	c, err = r.dispatch(ctx, widened, t)
	return r.settle(ctx, t, widened, c, err)
}

func (r *scheduling) dispatch(ctx context.Context, o subagents.Order, t subagents.Trace) (subagents.Completion, error) {
	c, err := r.scheduler.RunOrder(ctx, o, t)
	return answerHandback(failedCompletion(c, t, err)), err
}

func (r *scheduling) settle(
	ctx context.Context, t subagents.Trace, o subagents.Order, c subagents.Completion, err error,
) (status.WorkStatus, error) {
	state := CompletionStatus(c, err)
	if state == status.WorkPassed && r.scheduler.Land != nil {
		if err = r.land(ctx, o, c); err != nil {
			state = CompletionStatus(c, err)
		}
	}
	return state, errors.Join(err, r.record(t, "order", state, nil, orderWhy(state, c, err)))
}

// land lands a passed order; a canceled run lands nothing more, and a landing it cut off counts as canceled.
func (r *scheduling) land(ctx context.Context, o subagents.Order, c subagents.Completion) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := r.scheduler.Land(ctx, o, c)
	if err == nil {
		return nil
	}
	return errors.Join(err, ctx.Err())
}

func (r *scheduling) setLive(key ids.OrderKey, state status.WorkStatus) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.live[key] = state
}

// parkedOrder is an order whose NEEDS_CONTEXT paths are owned by live orders; it reruns widened after they pass.
type parkedOrder struct {
	order  subagents.Order
	deps   []ids.OrderKey
	owners []ids.OrderKey
	paths  []string
}

// widen returns the order with the paths a NEEDS_CONTEXT hand-back asked for and the live orders that still own them.
func (r *scheduling) widen(o subagents.Order, c subagents.Completion, err error) (subagents.Order, []ids.OrderKey, bool) {
	if err != nil || c.Status != status.DispatchOK || c.Handback == nil ||
		c.Handback.Status != status.HandbackNeedsContext || len(c.Handback.NeedsOwns) == 0 {
		return o, nil, false
	}
	paths, ok := grantablePaths(c.Handback.NeedsOwns)
	if !ok {
		return o, nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var owners []ids.OrderKey
	for _, other := range r.run.Orders {
		if other.Key == o.Key || r.live[other.Key].Terminal() || r.followsLocked(other.Key, o.Key, map[ids.OrderKey]bool{}) {
			continue
		}
		if ownsOverlap(append(slices.Clone(other.Owns), r.widened[other.Key]...), paths) {
			owners = append(owners, other.Key)
		}
	}
	if r.widened == nil {
		r.widened = map[ids.OrderKey][]string{}
	}
	r.widened[o.Key] = append(r.widened[o.Key], paths...)
	o.Owns = append(slices.Clone(o.Owns), paths...)
	if len(owners) > 0 {
		if r.parked == nil {
			r.parked = map[ids.OrderKey]*parkedOrder{}
		}
		r.parked[o.Key] = &parkedOrder{order: o, deps: slices.Concat(r.graph.deps[o.Key], owners), owners: owners, paths: c.Handback.NeedsOwns}
	}
	return o, owners, true
}

// followsLocked reports whether key runs after target through dependencies or parked orders' owners.
func (r *scheduling) followsLocked(key, target ids.OrderKey, seen map[ids.OrderKey]bool) bool {
	if seen[key] {
		return false
	}
	seen[key] = true
	next := slices.Clone(r.graph.deps[key])
	if p := r.parked[key]; p != nil {
		next = append(next, p.owners...)
	}
	for _, dep := range next {
		if dep == target || r.followsLocked(dep, target, seen) {
			return true
		}
	}
	return false
}

// releaseParked returns up to room parked orders not in flight whose owners all passed; a failed owner ends the wait.
func (r *scheduling) releaseParked(inFlight map[ids.OrderKey]bool, room int) []*parkedOrder {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*parkedOrder
	for _, o := range r.run.Orders {
		p := r.parked[o.Key]
		if p == nil || inFlight[o.Key] || len(out) == room {
			continue
		}
		pending, failed := false, false
		for _, owner := range p.owners {
			switch s := r.live[owner]; {
			case s == status.WorkPassed:
			case s.Terminal():
				failed = true
			default:
				pending = true
			}
		}
		if pending && !failed {
			continue
		}
		delete(r.parked, o.Key)
		if failed {
			r.live[o.Key] = status.WorkStopped
			continue
		}
		out = append(out, p)
	}
	return out
}

func (r *scheduling) isParked(key ids.OrderKey) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.parked[key] != nil
}

var rootShared = []string{"go.mod", "go.sum", "internal/assets/layers.toml", "README.md", "Makefile", "CLAUDE.md", "internal/cli/root.go"}

// coversRootShared reports whether p is a root-shared file or a directory containing one.
func coversRootShared(p string) bool {
	return slices.ContainsFunc(rootShared, func(f string) bool { return f == p || strings.HasPrefix(f, p+"/") })
}

// grantablePaths cleans repo-relative paths; false when one leaves the repository or is root-shared.
func grantablePaths(paths []string) ([]string, bool) {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		clean := filepath.ToSlash(filepath.Clean(strings.TrimSpace(p)))
		if clean == "." || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") || coversRootShared(clean) {
			return nil, false
		}
		out = append(out, clean)
	}
	return out, true
}

// maxWhyRunes bounds a transition's reason so one long hand-back line cannot bloat the run log.
const maxWhyRunes = 300

// orderWhy names what kept an order out of passed so the run log carries the reason; "" when it passed.
func orderWhy(state status.WorkStatus, c subagents.Completion, err error) string {
	if state == status.WorkPassed {
		return ""
	}
	var why string
	switch {
	case err != nil:
		why = err.Error()
	case c.Error != "":
		why = c.Error
	case c.Verify != nil && c.Verify.Verdict != status.VerdictPass:
		why = fmt.Sprintf("verify %s %s: %s", c.Verify.Name, c.Verify.Verdict, c.Verify.Reason)
	case c.FindingsOpen != nil && *c.FindingsOpen > 0:
		why = fmt.Sprintf("%d findings open", *c.FindingsOpen)
	case c.Handback == nil:
		why = "no hand-back"
	default:
		why = "hand-back " + string(c.Handback.Status) + ": " + c.Handback.Summary
		if len(c.Handback.Unfixed) > 0 {
			why = "hand-back " + string(c.Handback.Status) + ": " + c.Handback.Unfixed[0]
		}
	}
	return textx.Truncate(why, maxWhyRunes)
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
	Executor       Executor
	once           sync.Once
	MinConcurrency int
	Concurrency    int
	MaxConcurrency int
	Cooldown       time.Duration
	lim            *parallel.AdaptiveLimiter
}

func (b *BoundedExecutor) limiter() *parallel.AdaptiveLimiter {
	b.once.Do(func() {
		initC := max(1, b.Concurrency)
		maxC := max(initC, b.MaxConcurrency)
		minC := initC
		if maxC > initC {
			minC = min(initC, max(1, cmp.Or(b.MinConcurrency, min(2, initC))))
		}
		b.lim = parallel.NewAdaptiveLimiter(parallel.AdaptiveConfig{
			Min: minC, Initial: initC, Max: maxC, Cooldown: b.Cooldown,
		})
	})
	return b.lim
}

// MaxLimit returns the upper concurrency bound configured on b.
func (b *BoundedExecutor) MaxLimit() int { return b.limiter().Max() }

// Stats returns live adaptive concurrency metrics for b.
func (b *BoundedExecutor) Stats() parallel.AdaptiveStats { return b.limiter().Stats() }

// AcquireLease reserves one concurrency lease with zero heap allocations on the uncontended path.
func (b *BoundedExecutor) AcquireLease(ctx context.Context) (parallel.Lease, error) {
	return b.limiter().Acquire(ctx)
}

// Acquire reserves one concurrency slot, returning a release function or ctx.Err() if canceled while waiting.
func (b *BoundedExecutor) Acquire(ctx context.Context) (func(), error) {
	return b.limiter().AcquireFunc(ctx)
}

func (b *BoundedExecutor) RunStep(ctx context.Context, spec subagents.LaunchSpec) (subagents.Completion, error) {
	lease, err := b.AcquireLease(ctx)
	if err != nil {
		return subagents.Completion{}, err
	}
	outcome := parallel.OutcomeIgnore
	defer func() { lease.Release(outcome) }()
	comp, runErr := b.Executor.RunStep(ctx, spec)
	outcome = classifyStepOutcome(comp, runErr)
	return comp, runErr
}

// RunStepStream bounds streaming step execution under the shared slot cap when the underlying executor supports it.
func (b *BoundedExecutor) RunStepStream(
	ctx context.Context, spec subagents.LaunchSpec, onMsg func(subagents.StreamMsg),
) (subagents.Completion, error) {
	lease, err := b.AcquireLease(ctx)
	if err != nil {
		return subagents.Completion{}, err
	}
	outcome := parallel.OutcomeIgnore
	defer func() { lease.Release(outcome) }()
	var comp subagents.Completion
	var runErr error
	if sse, ok := b.Executor.(subagents.StreamStepExecutor); ok {
		comp, runErr = sse.RunStepStream(ctx, spec, onMsg)
	} else {
		comp, runErr = b.Executor.RunStep(ctx, spec)
	}
	outcome = classifyStepOutcome(comp, runErr)
	return comp, runErr
}

func classifyStepOutcome(comp subagents.Completion, err error) parallel.Outcome {
	if errors.Is(err, context.Canceled) || comp.Status == status.DispatchCanceled {
		return parallel.OutcomeIgnore
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return parallel.OutcomeThrottle
	}
	switch comp.ErrorKind {
	case status.ErrRateLimit, status.ErrQuota, status.ErrTimeout, status.ErrTransient:
		return parallel.OutcomeThrottle
	}
	if err != nil || comp.Status != status.DispatchOK {
		return parallel.OutcomeError
	}
	return parallel.OutcomeOK
}

// OrderDAG retains declaration order as the deterministic tie-breaker for every topological wave.
type OrderDAG struct {
	orders []subagents.Order
	deps   map[ids.OrderKey][]ids.OrderKey
	edges  []subagents.Edge
}

// NewOrderDAG combines after, overlap and indirect edges and rejects unknown references or cycles.
func NewOrderDAG(orders []subagents.Order, edges ...subagents.Edge) (*OrderDAG, error) {
	d := &OrderDAG{orders: append([]subagents.Order(nil), orders...), deps: map[ids.OrderKey][]ids.OrderKey{}}
	for _, o := range orders {
		if _, exists := d.deps[o.Key]; exists || !o.Key.IsValid() {
			return nil, fmt.Errorf("invalid or duplicate order %q", o.Key)
		}
		d.deps[o.Key] = append([]ids.OrderKey(nil), o.After...)
	}
	d.addOwnershipEdges()
	if err := d.addEdges(edges); err != nil {
		return nil, err
	}
	if err := d.validateRefs(); err != nil {
		return nil, err
	}
	if _, err := d.Waves(); err != nil {
		return nil, err
	}
	return d, nil
}

func (d *OrderDAG) addEdges(edges []subagents.Edge) error {
	for _, edge := range edges {
		d.edges = append(d.edges, edge)
		switch edge.Kind {
		case subagents.EdgeBlockedBy, subagents.EdgeOverlap, subagents.EdgeIndirect:
			to := ids.OrderKey(edge.To)
			if _, ok := d.deps[to]; !ok {
				return fmt.Errorf("edge names unknown order %q", to)
			}
			d.deps[to] = append(d.deps[to], ids.OrderKey(edge.From))
		}
	}
	return nil
}

func (d *OrderDAG) addOwnershipEdges() {
	for i, o := range d.orders {
		for _, prior := range d.orders[:i] {
			if prior.Status == status.WorkCanceled || o.Status == status.WorkCanceled {
				continue
			}
			evidence := overlapEvidence(prior.Owns, o.Owns)
			if len(evidence) == 0 {
				continue
			}
			d.deps[o.Key] = append(d.deps[o.Key], prior.Key)
			d.edges = append(d.edges, subagents.Edge{From: string(prior.Key), To: string(o.Key),
				Kind: subagents.EdgeOverlap, Source: subagents.SourceComputed, Evidence: evidence})
		}
	}
}

func overlapEvidence(a, b []string) []string {
	var out []string
	for _, first := range a {
		for _, second := range b {
			if PathsOverlap(first, second) {
				out = append(out, first+" / "+second)
			}
		}
	}
	return out
}

// Edges includes authored after relations and computed ownership serialization for run definitions.
func (d *OrderDAG) Edges() []subagents.Edge {
	out := append([]subagents.Edge(nil), d.edges...)
	for _, o := range d.orders {
		for _, dep := range o.After {
			out = append(out, subagents.Edge{From: string(dep), To: string(o.Key), Kind: subagents.EdgeBlockedBy, Source: subagents.SourceAuthored})
		}
	}
	return out
}

func (d *OrderDAG) validateRefs() error {
	for _, key := range slices.Sorted(maps.Keys(d.deps)) {
		for _, dep := range d.deps[key] {
			if _, ok := d.deps[dep]; !ok {
				return fmt.Errorf("order %s: unknown dependency %q", key, dep)
			}
		}
	}
	return nil
}

// Waves computes Kahn levels; phase labels and runtime gates do not change the topology.
func (d *OrderDAG) Waves() ([][]ids.OrderKey, error) {
	done := map[ids.OrderKey]bool{}
	var waves [][]ids.OrderKey
	for len(done) < len(d.orders) {
		var wave []ids.OrderKey
		for _, o := range d.orders {
			if !done[o.Key] && allDone(d.deps[o.Key], done) {
				wave = append(wave, o.Key)
			}
		}
		if len(wave) == 0 {
			return nil, fmt.Errorf("order dependency cycle among %d remaining orders", len(d.orders)-len(done))
		}
		for _, key := range wave {
			done[key] = true
		}
		waves = append(waves, wave)
	}
	return waves, nil
}

func allDone(deps []ids.OrderKey, done map[ids.OrderKey]bool) bool {
	for _, dep := range deps {
		if !done[dep] {
			return false
		}
	}
	return true
}

// ReadyOrders returns only unstarted work with passed dependencies and answered or dropped explicit gates.
func (d *OrderDAG) ReadyOrders(states map[ids.OrderKey]status.WorkStatus, gates map[ids.GateKey]status.GateStatus) []subagents.Order {
	done := map[ids.OrderKey]bool{}
	for _, o := range d.orders {
		done[o.Key] = orderState(o, states) == status.WorkPassed
	}
	var out []subagents.Order
	for _, o := range d.orders {
		if !eligible(o, orderState(o, states), gates) {
			continue
		}
		if allDone(d.deps[o.Key], done) {
			out = append(out, o)
		}
	}
	return out
}

func eligible(o subagents.Order, s status.WorkStatus, gates map[ids.GateKey]status.GateStatus) bool {
	switch s {
	case status.WorkPending, status.WorkReady, status.WorkBlocked:
	default:
		return false
	}
	return o.Hold == "" && !o.Manual && !o.Inline && gatesReady(o.Gates, gates)
}

func orderState(o subagents.Order, states map[ids.OrderKey]status.WorkStatus) status.WorkStatus {
	if s := states[o.Key]; s != "" {
		return s
	}
	if o.Status != "" {
		return o.Status
	}
	return status.WorkPending
}

func gatesReady(keys []ids.GateKey, gates map[ids.GateKey]status.GateStatus) bool {
	for _, key := range keys {
		if gates[key] != status.GateAnswered && gates[key] != status.GateDropped {
			return false
		}
	}
	return true
}

// PathsOverlap is conservative for globs: their fixed directory prefixes must be disjoint.
func PathsOverlap(a, b string) bool {
	a, b = ownershipRoot(a), ownershipRoot(b)
	return a == "." || b == "." || a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func ownershipRoot(p string) string {
	p = filepath.ToSlash(filepath.Clean(p))
	if i := strings.IndexAny(p, "*?["); i >= 0 {
		prefix := p[:i]
		if trimmed, ok := strings.CutSuffix(prefix, "/"); ok {
			return trimmed
		}
		return filepath.ToSlash(filepath.Dir(prefix))
	}
	return strings.TrimSuffix(p, "/")
}
