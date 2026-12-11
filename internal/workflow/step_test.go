package workflow

import (
	"context"
	"testing"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

type stubStep[T any] struct {
	fn func(ctx context.Context, b Brief[T]) (Result[T], error)
}

func (s stubStep[T]) Run(ctx context.Context, b Brief[T]) (Result[T], error) { return s.fn(ctx, b) }

func TestUntilCombinatorsWithLoopWith(t *testing.T) {
	// UntilAny(UntilMatch, UntilTokens) stops on cumulative token cap across rounds.
	step := stubStep[string]{fn: func(_ context.Context, b Brief[string]) (Result[string], error) {
		return Result[string]{
			Output: b.Input + "+",
			Status: status.ResultOK,
			Leaves: []subagents.LeafOutcome{{
				Status: status.ResultOK,
				Usage:  meter.Usage{InputTokens: 30, OutputTokens: 20},
			}},
		}, nil
	}}
	loop := LoopWith(step, LoopOptions[string]{
		Bound: 10,
		Until: UntilAny(
			UntilMatch(func(s string) bool { return s == "never" }),
			UntilTokens[string](120), // 50 tokens/round -> stops at round 3 (150 >= 120)
		),
	})
	res, err := loop.Run(t.Context(), Brief[string]{Input: "x"})
	if err != nil || res.Loop == nil || res.Loop.Exit != status.LoopUntil || res.Loop.Rounds != 3 {
		t.Fatalf("token-capped loop = (res=%+v, err=%v), want LoopUntil at round 3", res, err)
	}

	// UntilAll + UntilMinRounds + UntilNot.
	cond := UntilAll(
		UntilMinRounds(2, UntilMatch(func(s string) bool { return len(s) >= 2 })),
		UntilNot(UntilMatch(func(s string) bool { return s == "bad" })),
	)
	if ok, err := cond(1, Result[string]{Output: "xx"}); err != nil || ok {
		t.Fatalf("round 1 should not stop before minRounds=2, got (%t, %v)", ok, err)
	}
	if ok, err := cond(2, Result[string]{Output: "bad"}); err != nil || ok {
		t.Fatalf("round 2 with 'bad' should not stop due to UntilNot, got (%t, %v)", ok, err)
	}
	if ok, err := cond(2, Result[string]{Output: "good"}); err != nil || !ok {
		t.Fatalf("round 2 with 'good' should stop, got (%t, %v)", ok, err)
	}
}

func TestUntilUnchangedResetsAcrossRuns(t *testing.T) {
	outputs := []string{"a", "b", "b"}
	idx := 0
	step := stubStep[string]{fn: func(_ context.Context, _ Brief[string]) (Result[string], error) {
		out := outputs[idx]
		idx++
		return Result[string]{Output: out, Status: status.ResultOK}, nil
	}}
	loop := LoopWith(step, LoopOptions[string]{
		Bound: 5,
		Until: UntilUnchanged[string](nil),
	})
	res, err := loop.Run(t.Context(), Brief[string]{Input: "start"})
	if err != nil || res.Loop == nil || res.Loop.Exit != status.LoopUntil || res.Loop.Rounds != 3 {
		t.Fatalf("first run = (res=%+v, err=%v), want LoopUntil at round 3", res, err)
	}

	// Second run on the same loop resets at round 1 ("b" on round 1 must not immediately match prior run's "b").
	outputs = []string{"b", "c", "c"}
	idx = 0
	res2, err := loop.Run(t.Context(), Brief[string]{Input: "start"})
	if err != nil || res2.Loop == nil || res2.Loop.Exit != status.LoopUntil || res2.Loop.Rounds != 3 {
		t.Fatalf("second run = (res=%+v, err=%v), want LoopUntil at round 3", res2, err)
	}
}
