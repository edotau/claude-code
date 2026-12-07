package pattern

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// Wave is one concurrent layer of independent steps whose owns are disjoint within the wave.
type Wave[T any] struct {
	Name  string
	Steps []Step[T, T]
	Opts  *Options[T] // nil inherits WaveOptions.FanOut
}

// WaveOptions configures multi-wave execution across dependent waves.
type WaveOptions[T any] struct {
	FanOut Options[T]
	// NextBase optionally resolves the git base revision for the next wave after waveIdx completes and consolidates.
	NextBase func(ctx context.Context, waveIdx int, prev Result[T]) (string, error)
}

type wavesStep[T any] struct {
	waves []Step[T, T]
	specs []subagents.Brief
	opts  WaveOptions[T]
}

// Waves validates every wave's disjoint ownership upfront, then executes waves sequentially with parallel fan-out
// inside each wave and typed output + base-revision handoff between waves.
func Waves[T any](r *Runner, opts WaveOptions[T], waves ...Wave[T]) (Step[T, T], error) {
	if r == nil || len(waves) == 0 {
		return nil, errors.New("pattern: waves needs a runner and at least one wave")
	}
	built := make([]Step[T, T], len(waves))
	specs := make([]subagents.Brief, len(waves))
	for i, w := range waves {
		if len(w.Steps) == 0 {
			return nil, fmt.Errorf("pattern: wave %d has no steps", i)
		}
		fo := opts.FanOut
		if w.Opts != nil {
			fo = *w.Opts
		}
		step, err := FanOut(r, fo, w.Steps...)
		if err != nil {
			return nil, fmt.Errorf("pattern: wave %d: %w", i, err)
		}
		built[i] = step
		specs[i], _ = specOf(step)
	}
	return &wavesStep[T]{waves: built, specs: specs, opts: opts}, nil
}

// Spec is the union of what every wave may write.
func (w *wavesStep[T]) Spec() (subagents.Brief, bool) { return union(w.specs...), true }

// Run executes each wave in order, stopping on failure or cancellation and threading Output and NextBase forward.
func (w *wavesStep[T]) Run(ctx context.Context, b Brief[T]) (Result[T], error) {
	run := copyBrief(b.Brief)
	run.ID = ""
	in := b.Input
	var allLeaves [][]subagents.LeafOutcome
	var touched []string
	var last Result[T]
	overall := status.ResultOK
	for i, wave := range w.waves {
		res, err := wave.Run(ctx, Brief[T]{Brief: copyBrief(run), Input: in})
		allLeaves = append(allLeaves, res.Leaves)
		touched = appendUnique(touched, res.Touched...)
		overall = worse(overall, res.Status)
		last = res
		last.Leaves = concatLeaves(allLeaves...)
		last.Touched = slices.Clone(touched)
		last.Status = overall
		last.ID = ""
		if err != nil || res.Status == status.ResultFailed {
			return last, err
		}
		in = res.Output
		if w.opts.NextBase != nil && i+1 < len(w.waves) {
			nextBase, err := w.opts.NextBase(ctx, i, res)
			if err != nil {
				last.Status = status.ResultFailed
				return last, fmt.Errorf("pattern: wave %d next base: %w", i, err)
			}
			if nextBase != "" {
				run.Base = nextBase
			}
		}
	}
	return last, nil
}

func countDelivered[Out any](results []Result[Out], errs []error) int {
	n := 0
	for i, r := range results {
		if errs[i] == nil && r.Status != status.ResultFailed {
			n++
		}
	}
	return n
}
