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
