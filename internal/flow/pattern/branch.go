package pattern

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// branch runs the one target its pick names.
type branch[K comparable, In, Out any] struct {
	pick    func(In) K
	all     []K
	targets map[K]Step[In, Out]
}

// Branch runs the target that pick names for the input; K is a Go enum and all lists every value of it.
// A value of all without a target, or a target whose key is not in all, is a construction error.
func Branch[K comparable, In, Out any](
	pick func(In) K, all []K, targets map[K]Step[In, Out],
) (Step[In, Out], error) {
	if pick == nil || len(all) == 0 {
		return nil, errors.New("pattern: branch needs a pick function and every value of its key")
	}
	for _, k := range all {
		if targets[k] == nil {
			return nil, fmt.Errorf("pattern: branch has no target for %v", k)
		}
	}
	for k := range targets {
		if !slices.Contains(all, k) {
			return nil, fmt.Errorf("pattern: branch target %v is not a value of its key", k)
		}
	}
	return branch[K, In, Out]{pick: pick, all: slices.Clone(all), targets: maps.Clone(targets)}, nil
}

// Run picks on a copy of the input, so pick cannot change what the target receives.
func (br branch[K, In, Out]) Run(ctx context.Context, b Brief[In]) (Result[Out], error) {
	in, err := clone(b.Input)
	if err != nil {
		return Result[Out]{Status: status.ResultFailed}, err
	}
	k := br.pick(in)
	target, ok := br.targets[k]
	if !ok {
		return Result[Out]{Status: status.ResultFailed}, fmt.Errorf("pattern: branch picked %v, which has no target", k)
	}
	return target.Run(ctx, b)
}

// Spec is what any target may write, since any may be picked.
func (br branch[K, In, Out]) Spec() (subagents.Brief, bool) {
	specs := make([]subagents.Brief, 0, len(br.all))
	ok := true
	for _, k := range br.all {
		s, has := specOf(br.targets[k])
		specs = append(specs, s)
		ok = ok && has
	}
	return union(specs...), ok
}
