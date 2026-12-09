package workflow

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
)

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
