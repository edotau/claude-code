package pattern

import (
	"context"
	"fmt"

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

// loop runs body on its own output at most bound times.
type loop[T any] struct {
	body  Step[T, T]
	bound int
}

// Loop runs body on its own output until a result is Done, fails, or bound rounds ran; a bound below 1 fails at Run.
// The result is the last round's, with every round's leaves; Done false after bound rounds says the bound ended it.
func Loop[T any](body Step[T, T], bound int) Step[T, T] {
	return loop[T]{body: body, bound: bound}
}

// Run runs the rounds in order; each round's leaves mint their own dispatch ids.
func (l loop[T]) Run(ctx context.Context, b Brief[T]) (Result[T], error) {
	if l.bound < 1 {
		return Result[T]{Status: status.ResultFailed}, fmt.Errorf("pattern: loop bound %d is below 1", l.bound)
	}
	run := b.Brief
	run.ID = ""
	in := b.Input
	var rounds [][]subagents.LeafOutcome
	var res Result[T]
	for range l.bound {
		var err error
		res, err = l.body.Run(ctx, Brief[T]{Brief: run, Input: in})
		rounds = append(rounds, res.Leaves)
		res.Leaves = concatLeaves(rounds...)
		if err != nil || res.Status == status.ResultFailed || res.Done {
			return res, err
		}
		in = res.Output
	}
	return res, nil
}

// Spec is what the body may write.
func (l loop[T]) Spec() (subagents.Brief, bool) { return specOf(l.body) }
