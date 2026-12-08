package pattern

import (
	"context"
	"fmt"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// chain runs first, then second on first's output.
type chain[A, B, C any] struct {
	first  Step[A, B]
	second Step[B, C]
}

// Chain runs first, then second on its output; the types meet at B, so a mismatched chain does not compile.
// A failed first step ends the chain; Patch and Touched are the last step's, Leaves lists both steps' leaves.
func Chain[A, B, C any](first Step[A, B], second Step[B, C]) Step[A, C] {
	return chain[A, B, C]{first: first, second: second}
}

// Run runs both steps in order; each mints its own dispatch ids.
func (c chain[A, B, C]) Run(ctx context.Context, b Brief[A]) (Result[C], error) {
	run := b.Brief
	run.ID = ""
	r1, err := c.first.Run(ctx, Brief[A]{Brief: run, Input: b.Input})
	if err != nil || r1.Status == status.ResultFailed {
		return recast[C](r1), err
	}
	r2, err := c.second.Run(ctx, Brief[B]{Brief: run, Input: r1.Output})
	r2.Leaves = concatLeaves(r1.Leaves, r2.Leaves)
	r2.Status = worse(r1.Status, r2.Status)
	r2.ID = ""
	return r2, err
}

// Spec is what either step may write.
func (c chain[A, B, C]) Spec() (subagents.Brief, bool) {
	s1, ok1 := specOf(c.first)
	s2, ok2 := specOf(c.second)
	return union(s1, s2), ok1 && ok2
}

// LoopOptions bounds a loop and says when it may end before the bound.
type LoopOptions[T any] struct {
	Bound   int           // the most rounds to run; below 1 fails at Run
	Timeout time.Duration // wall clock for all rounds together; zero leaves the limit to ctx
	// Until is read after every round that did not fail; true ends the loop, as a result's Done always does.
	Until func(round int, res Result[T]) (bool, error)
	// NextBase optionally resolves the git base of the next round, so a round that wrote starts from its result.
	NextBase func(ctx context.Context, round int, prev Result[T]) (string, error)
}

// loop runs body on its own output until a round ends it or the bound is reached.
type loop[T any] struct {
	body Step[T, T]
	opts LoopOptions[T]
}

// Loop runs body on its own output until a result is Done, fails, or bound rounds ran; a bound below 1 fails at Run.
// The result is the last round's, with every round's leaves; Done false after bound rounds says the bound ended it.
func Loop[T any](body Step[T, T], bound int) Step[T, T] {
	return LoopWith(body, LoopOptions[T]{Bound: bound})
}

// LoopWith is Loop with a stop condition, a wall-clock limit and a base per round; Result.Loop says how it ended.
func LoopWith[T any](body Step[T, T], opts LoopOptions[T]) Step[T, T] {
	return loop[T]{body: body, opts: opts}
}

// Run runs the rounds in order; each round's leaves mint their own dispatch ids.
func (l loop[T]) Run(ctx context.Context, b Brief[T]) (Result[T], error) {
	if l.opts.Bound < 1 {
		return Result[T]{Status: status.ResultFailed}, fmt.Errorf("pattern: loop bound %d is below 1", l.opts.Bound)
	}
	if l.opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, l.opts.Timeout)
		defer cancel()
	}
	run := b.Brief
	run.ID = ""
	in := b.Input
	var rounds [][]subagents.LeafOutcome
	var res Result[T]
	for round := 1; round <= l.opts.Bound; round++ {
		if ctx.Err() != nil { // no round starts on a spent context, so no dispatch is minted for it
			return interrupted(res, round-1, ctx.Err()), nil
		}
		var err error
		res, err = l.body.Run(ctx, Brief[T]{Brief: run, Input: in})
		rounds = append(rounds, res.Leaves)
		res.Leaves = concatLeaves(rounds...)
		exit, stop, err := l.stop(ctx, round, res, err)
		if !stop && round < l.opts.Bound {
			exit, stop, err = l.advance(ctx, round, res, &run)
		}
		if stop {
			res.Loop = &subagents.LoopOutcome{Exit: exit, Rounds: round}
			return res, err
		}
		in = res.Output
	}
	res.Loop = &subagents.LoopOutcome{Exit: status.LoopMaxIter, Rounds: l.opts.Bound}
	return res, nil
}

// stop reads one finished round: whether it ends the loop, and why.
func (l loop[T]) stop(ctx context.Context, round int, res Result[T], err error) (status.LoopExit, bool, error) {
	switch {
	case ctx.Err() != nil && (err != nil || res.Status == status.ResultFailed):
		return status.LoopCanceled, true, err // the spent context cut this round
	case err != nil:
		return status.LoopError, true, err
	case res.Status == status.ResultFailed:
		return status.LoopStageFailed, true, nil
	case res.Done:
		return status.LoopUntil, true, nil
	case l.opts.Until == nil:
		return "", false, nil
	}
	met, err := l.opts.Until(round, res)
	if err != nil {
		return status.LoopError, true, fmt.Errorf("pattern: loop until after round %d: %w", round, err)
	}
	return status.LoopUntil, met, nil
}

// advance moves the run brief to the next round's base when the loop has a NextBase.
func (l loop[T]) advance(ctx context.Context, round int, res Result[T], run *subagents.Brief) (status.LoopExit, bool, error) {
	if l.opts.NextBase == nil {
		return "", false, nil
	}
	base, err := l.opts.NextBase(ctx, round, res)
	if err != nil {
		return status.LoopError, true, fmt.Errorf("pattern: loop round %d next base: %w", round, err)
	}
	if base != "" {
		run.Base = base
	}
	return "", false, nil
}

// interrupted is the result of a loop cut between rounds: the last round's, no longer whole, or a failure before any.
func interrupted[T any](last Result[T], rounds int, cause error) Result[T] {
	if rounds == 0 {
		last = failed[T]("", kindOf(cause, status.ErrCanceled), cause)
		last.Leaves = nil // no leaf ran
	}
	last.Status = worse(last.Status, status.ResultPartial)
	last.Loop = &subagents.LoopOutcome{Exit: status.LoopCanceled, Rounds: rounds}
	return last
}

// Spec is what the body may write.
func (l loop[T]) Spec() (subagents.Brief, bool) { return specOf(l.body) }
