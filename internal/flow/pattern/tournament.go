package pattern

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"golang.org/x/sync/errgroup"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// Candidate is one non-failed tournament contestant handed to the judge.
type Candidate[Out any] struct {
	Index  int
	Result Result[Out]
}

// TournamentOptions configures how Tournament selects a single winner from concurrent isolated candidates.
type TournamentOptions[Out any] struct {
	// Judge receives all non-failed candidates in plan order and returns the winning Candidate.Index.
	// When nil, the first succeeded candidate in plan order wins.
	Judge func(ctx context.Context, candidates []Candidate[Out]) (int, error)
}

type tournament[In, Out any] struct {
	r          *Runner
	opts       TournamentOptions[Out]
	candidates []Step[In, Out]
	specs      []subagents.Brief
}

// Tournament races candidate steps concurrently in isolated worktrees and returns the single judge-selected winner.
// Unlike FanOut, candidates may target overlapping owns because only one winner's patch is kept.
func Tournament[In, Out any](r *Runner, opts TournamentOptions[Out], candidates ...Step[In, Out]) (Step[In, Out], error) {
	if r == nil || len(candidates) == 0 {
		return nil, errors.New("pattern: tournament needs a runner and at least one candidate")
	}
	specs := make([]subagents.Brief, len(candidates))
	for i, c := range candidates {
		spec, ok := specOf(c)
		if c == nil || !ok {
			return nil, fmt.Errorf("pattern: tournament candidate %d does not expose its spec", i)
		}
		specs[i] = spec
	}
	return &tournament[In, Out]{r: r, opts: opts, candidates: slices.Clone(candidates), specs: specs}, nil
}

// Spec is the union of what any candidate may write.
func (t *tournament[In, Out]) Spec() (subagents.Brief, bool) { return union(t.specs...), true }

// Run launches all candidates concurrently, runs Judge over succeeded contestants, and returns the winning result.
func (t *tournament[In, Out]) Run(ctx context.Context, b Brief[In]) (Result[Out], error) {
	run := copyBrief(b.Brief)
	run.ID = ""
	rawInput, err := json.Marshal(b.Input)
	if err != nil {
		return Result[Out]{Status: status.ResultFailed}, fmt.Errorf("pattern: copy input: %w", err)
	}
	briefs, err := prepareMemberBriefs[In](t.candidates, run, rawInput)
	if err != nil {
		return Result[Out]{Status: status.ResultFailed}, err
	}
	results, errs := t.race(ctx, briefs)
	if err := errors.Join(errs...); errors.Is(err, ErrStopped) {
		return gather(results, errs), ErrStopped
	}
	return t.pickWinner(ctx, results, errs)
}

func (t *tournament[In, Out]) race(ctx context.Context, briefs []Brief[In]) ([]Result[Out], []error) {
	results := make([]Result[Out], len(t.candidates))
	errs := make([]error, len(t.candidates))
	var g errgroup.Group
	g.SetLimit(min(len(t.candidates), t.r.cfg.Slots))
	for i, cand := range t.candidates {
		g.Go(func() error {
			results[i], errs[i] = cand.Run(ctx, briefs[i])
			return nil
		})
	}
	_ = g.Wait()
	return results, errs
}

func (t *tournament[In, Out]) pickWinner(ctx context.Context, results []Result[Out], errs []error) (Result[Out], error) {
	allLeaves := make([][]subagents.LeafOutcome, len(results))
	var delivered []Candidate[Out]
	for i, r := range results {
		allLeaves[i] = memberLeaves(r, errs[i])
		if errs[i] == nil && r.Status != status.ResultFailed {
			delivered = append(delivered, Candidate[Out]{Index: i, Result: r})
		}
	}
	if len(delivered) == 0 {
		out := gather(results, errs)
		out.Status = status.ResultFailed
		return out, nil
	}
	winIdx := delivered[0].Index
	if t.opts.Judge != nil {
		idx, err := t.opts.Judge(ctx, slices.Clone(delivered))
		if err != nil {
			out := gather(results, errs)
			out.Status = status.ResultFailed
			return out, fmt.Errorf("pattern: tournament judge: %w", err)
		}
		if idx < 0 || idx >= len(results) || errs[idx] != nil || results[idx].Status == status.ResultFailed {
			return Result[Out]{Status: status.ResultFailed, Leaves: concatLeaves(allLeaves...)},
				fmt.Errorf("pattern: tournament judge selected invalid candidate %d", idx)
		}
		winIdx = idx
	}
	win := results[winIdx]
	win.Leaves = concatLeaves(allLeaves...)
	return win, nil
}
