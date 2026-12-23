package workflow

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var errRaceLost = errors.New("workflow: race group already settled")

// DAGMetrics summarizes concurrency efficiency, critical-path ratio, straggler skew, and pattern hits for a DAG run.
type DAGMetrics struct {
	TotalTaskMS    int64   `json:"total_task_ms"`
	CriticalPathMS int64   `json:"critical_path_ms"`
	Parallelism    float64 `json:"parallelism"`
	CriticalRatio  float64 `json:"critical_ratio"`
	StragglerSkew  float64 `json:"straggler_skew"`
	StragglerKey   string  `json:"straggler_key,omitempty"`
	DedupeHits     int     `json:"dedupe_hits,omitempty"`
	RaceCanceled   int     `json:"race_canceled,omitempty"`
	HedgedWins     int     `json:"hedged_wins,omitempty"`
}

type raceGroupState struct {
	ctx      context.Context
	cancel   context.CancelCauseFunc
	target   int32
	explicit bool
	wins     atomic.Int32
}

type raceCoordinator struct {
	groups map[string]*raceGroupState
}

func newRaceCoordinator[S any](parent context.Context, tasks []GoroutineTask[S]) *raceCoordinator {
	var groups map[string]*raceGroupState
	for _, t := range tasks {
		name := strings.TrimSpace(t.RaceGroup)
		if name == "" {
			continue
		}
		if groups == nil {
			groups = make(map[string]*raceGroupState)
		}
		need := int32(max(1, t.FirstK))
		if existing, ok := groups[name]; ok {
			if t.FirstK > 0 && (!existing.explicit || need < existing.target) {
				existing.target = need
				existing.explicit = true
			}
			continue
		}
		gCtx, cancel := context.WithCancelCause(parent)
		groups[name] = &raceGroupState{ctx: gCtx, cancel: cancel, target: need, explicit: t.FirstK > 0}
	}
	if len(groups) == 0 {
		return nil
	}
	return &raceCoordinator{groups: groups}
}

func (rc *raceCoordinator) close() {
	if rc == nil {
		return
	}
	for _, g := range rc.groups {
		g.cancel(nil)
	}
}

func (rc *raceCoordinator) contextFor(parent context.Context, group string) context.Context {
	if rc == nil || group == "" {
		return parent
	}
	if g, ok := rc.groups[group]; ok {
		return g.ctx
	}
	return parent
}

func (rc *raceCoordinator) isSettled(group string) bool {
	if rc == nil || group == "" {
		return false
	}
	g, ok := rc.groups[group]
	return ok && g.wins.Load() >= g.target
}

func (rc *raceCoordinator) recordWin(group string) {
	if rc == nil || group == "" {
		return
	}
	g, ok := rc.groups[group]
	if !ok {
		return
	}
	if g.wins.Add(1) >= g.target {
		g.cancel(errRaceLost)
	}
}

func (rc *raceCoordinator) lostRace(group string, err error) bool {
	if rc == nil || group == "" || err == nil {
		return false
	}
	g, ok := rc.groups[group]
	if !ok {
		return false
	}
	return errors.Is(context.Cause(g.ctx), errRaceLost)
}

type poolTracker struct {
	limits map[string]int
}

func newPoolTracker(raw map[string]int) *poolTracker {
	if len(raw) == 0 {
		return nil
	}
	clean := make(map[string]int, len(raw))
	for k, v := range raw {
		if name := strings.TrimSpace(k); name != "" && v > 0 {
			clean[name] = v
		}
	}
	if len(clean) == 0 {
		return nil
	}
	return &poolTracker{limits: clean}
}

func poolAllows[S any](pt *poolTracker, pool string, tasks []GoroutineTask[S], states []uint8, staged []int) bool {
	if pt == nil || pool == "" {
		return true
	}
	capPool, ok := pt.limits[pool]
	if !ok || capPool <= 0 {
		return true
	}
	active := 0
	for i, st := range states {
		if st == nodeRunning && tasks[i].Pool == pool {
			active++
		}
	}
	for _, idx := range staged {
		if tasks[idx].Pool == pool {
			active++
		}
	}
	return active < capPool
}

type hedgeResult struct {
	val    any
	err    error
	backup bool
}

// guarded turns a panic in fn into its error, so one task cannot end a process that serves other sessions.
func guarded[Out any](fn func() (Out, error)) (out Out, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return fn()
}

func runHedgedFunc(
	ctx context.Context, delay time.Duration, primary, backup ConcurrentTaskFunc, in ConcurrentTaskInput,
) (any, bool, error) {
	if delay <= 0 {
		val, err := guarded(func() (any, error) { return primary(ctx, in) })
		return val, false, err
	}
	if backup == nil {
		backup = primary
	}
	pCtx, cancelP := context.WithCancel(ctx)
	defer cancelP()
	bCtx, cancelB := context.WithCancel(ctx)
	defer cancelB()
	ch := make(chan hedgeResult, 2)
	go func() {
		v, err := guarded(func() (any, error) { return primary(pCtx, in) })
		ch <- hedgeResult{val: v, err: err}
	}()
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r.val, false, r.err
	case <-timer.C:
		return awaitHedgedPair(bCtx, cancelP, cancelB, ch, backup, in)
	}
}

func awaitHedgedPair(
	bCtx context.Context, cancelP, cancelB context.CancelFunc,
	ch chan hedgeResult, backup ConcurrentTaskFunc, in ConcurrentTaskInput,
) (any, bool, error) {
	go func() {
		v, err := guarded(func() (any, error) { return backup(bCtx, in) })
		ch <- hedgeResult{val: v, err: err, backup: true}
	}()
	first := <-ch
	if first.err == nil {
		cancelLoser(first.backup, cancelP, cancelB)
		return first.val, first.backup, nil
	}
	second := <-ch
	if second.err == nil {
		cancelLoser(second.backup, cancelP, cancelB)
		return second.val, second.backup, nil
	}
	if first.backup {
		first, second = second, first
	}
	return first.val, false, errors.Join(first.err, fmt.Errorf("backup: %w", second.err))
}

func cancelLoser(backupWon bool, cancelP, cancelB context.CancelFunc) {
	if backupWon {
		cancelP()
		return
	}
	cancelB()
}

func computeDAGMetrics[S any](
	topo *dagTopology, settled []GoroutineTaskResult[S], wallMS int64, dedupeHits, raceCanceled, hedgedWins int,
) DAGMetrics {
	m := DAGMetrics{DedupeHits: dedupeHits, RaceCanceled: raceCanceled, HedgedWins: hedgedWins}
	var maxDur int64
	for i := range settled {
		ms := settled[i].Duration.Milliseconds()
		m.TotalTaskMS += ms
		if ms > maxDur {
			maxDur, m.StragglerKey = ms, settled[i].Key
		}
	}
	if maxDur == 0 {
		return m
	}
	n := len(settled)
	if topo != nil {
		n = max(n, len(topo.keys))
	}
	durs := make([]int64, n)
	samples := make([]int64, 0, len(settled))
	for i := range settled {
		r := &settled[i]
		ms := r.Duration.Milliseconds()
		if r.Index >= 0 && r.Index < len(durs) {
			durs[r.Index] = ms
		}
		if r.Duration > 0 {
			samples = append(samples, ms)
		}
	}
	m.CriticalPathMS = criticalPathDuration(topo, durs)
	denom := float64(max(int64(1), wallMS))
	m.Parallelism = roundMetric2(float64(m.TotalTaskMS) / denom)
	m.CriticalRatio = roundMetric2(float64(m.CriticalPathMS) / denom)
	med := medianInt64(samples)
	m.StragglerSkew = roundMetric2(float64(maxDur) / float64(max(int64(1), med)))
	return m
}

func criticalPathDuration(topo *dagTopology, durs []int64) int64 {
	if topo == nil || len(topo.parents) == 0 {
		var best int64
		for _, d := range durs {
			best = max(best, d)
		}
		return best
	}
	memo := make([]int64, len(topo.parents))
	seen := make([]bool, len(topo.parents))
	var solve func(int) int64
	solve = func(i int) int64 {
		if seen[i] {
			return memo[i]
		}
		seen[i] = true
		var up int64
		for _, p := range topo.parents[i] {
			up = max(up, solve(p))
		}
		if i < len(durs) {
			memo[i] = up + durs[i]
		} else {
			memo[i] = up
		}
		return memo[i]
	}
	var best int64
	for i := range topo.parents {
		best = max(best, solve(i))
	}
	return best
}

func medianInt64(samples []int64) int64 {
	slices.Sort(samples)
	mid := len(samples) / 2
	if len(samples)%2 == 1 {
		return samples[mid]
	}
	return (samples[mid-1] + samples[mid]) / 2
}

func roundMetric2(v float64) float64 {
	return math.Round(v*100) / 100
}

type dedupeFlight struct {
	ctx     context.Context
	cancel  context.CancelFunc
	waiters int
	done    bool
}

type concurrentRuntime struct {
	outMu      sync.RWMutex
	rootCtx    context.Context
	flightMu   sync.Mutex
	flights    map[string]*dedupeFlight
	dedupeHits atomic.Int32
	hedgedWins atomic.Int32
}

func (rt *concurrentRuntime) acquireFlight(key string, fallback context.Context) (*dedupeFlight, context.Context) {
	rt.flightMu.Lock()
	defer rt.flightMu.Unlock()
	if rt.flights == nil {
		rt.flights = make(map[string]*dedupeFlight)
	}
	f := rt.flights[key]
	if f == nil || f.done {
		base := rt.rootCtx
		if base == nil {
			base = context.WithoutCancel(fallback)
		}
		ctx, cancel := context.WithCancel(base)
		f = &dedupeFlight{ctx: ctx, cancel: cancel}
		rt.flights[key] = f
	}
	f.waiters++
	return f, f.ctx
}

func (rt *concurrentRuntime) releaseFlight(key string, f *dedupeFlight, finished bool) {
	if f == nil {
		return
	}
	rt.flightMu.Lock()
	var cancel context.CancelFunc
	if finished {
		if !f.done {
			f.done = true
			cancel = f.cancel
		}
		if rt.flights[key] == f {
			delete(rt.flights, key)
		}
	} else {
		f.waiters--
		if f.waiters <= 0 && !f.done {
			f.done = true
			cancel = f.cancel
			if rt.flights[key] == f {
				delete(rt.flights, key)
			}
		}
	}
	rt.flightMu.Unlock()
	if cancel != nil {
		cancel()
	}
}
