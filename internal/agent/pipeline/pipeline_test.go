package pipeline

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/edotau/claude-code/internal/routing/agentconfig"
)

func TestPipelineValidateRejectsBadShapeAndOverlay(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		p    Pipeline
	}{
		{name: "missing id", p: Pipeline{Stages: []Stage{{ID: "s", Builtin: "b"}}}},
		{name: "empty stages", p: Pipeline{ID: "p"}},
		{name: "both skill and builtin", p: Pipeline{ID: "p", Stages: []Stage{{ID: "s", Skill: "a", Builtin: "b"}}}},
		{name: "fanout not readonly", p: Pipeline{ID: "p", Stages: []Stage{{ID: "s", Skill: "r", FanOut: []Dispatch{{ID: "d", Routes: []agentconfig.Overlay{{Agent: "gemini"}}}}}}}},
		{name: "nested onFail", p: Pipeline{ID: "p", Stages: []Stage{{ID: "s", Skill: "r", OnFail: &RepairLoop{MaxRounds: 2, Repair: Stage{ID: "f", Skill: "fix", OnFail: &RepairLoop{MaxRounds: 1, Repair: Stage{ID: "x", Builtin: "b"}}}}}}}},
		{name: "bad overlay agent pi", p: Pipeline{ID: "p", Stages: []Stage{{ID: "s", Skill: "r", Routes: []agentconfig.Overlay{{Agent: "pi"}}}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := tc.p.Validate(); err == nil {
				t.Fatalf("expected Validate error for %s, got nil", tc.name)
			}
		})
	}
}

func TestRunnerFanOutRepairAndRoundsCap(t *testing.T) {
	t.Parallel()
	var reviewCalls, repairCalls atomic.Int32
	p := Pipeline{
		ID: "review-loop",
		Stages: []Stage{
			{ID: "simplify", Builtin: "review.simplify"},
			{
				ID:       "review",
				Skill:    "evaluate-code",
				ReadOnly: true,
				FanOut: []Dispatch{
					{ID: "r1", Routes: []agentconfig.Overlay{{Agent: "gemini"}}},
					{ID: "r2", Routes: []agentconfig.Overlay{{Agent: "codex"}}},
				},
				OnFail: &RepairLoop{
					MaxRounds: 2,
					Repair:    Stage{ID: "fix", Skill: "review-fix", Routes: []agentconfig.Overlay{{Agent: "claude"}}},
				},
			},
			{ID: "land", Builtin: "train.land"},
		},
	}
	var landed atomic.Bool
	r := Runner{
		Builtins: map[string]BuiltinHandler{
			"review.simplify": func(_ context.Context, _ ExecRequest) (StageOutcome, error) {
				return StageOutcome{Status: StatusPassed}, nil
			},
			"train.land": func(_ context.Context, _ ExecRequest) (StageOutcome, error) {
				landed.Store(true)
				return StageOutcome{Status: StatusPassed}, nil
			},
		},
		Skill: func(_ context.Context, req ExecRequest) (StageOutcome, error) {
			if req.Stage.ID == "fix" {
				repairCalls.Add(1)
				return StageOutcome{Status: StatusPassed}, nil
			}
			reviewCalls.Add(1)
			if req.Round == 1 {
				return StageOutcome{Status: StatusFailed, FindingsOpen: 1}, nil
			}
			return StageOutcome{Status: StatusPassed}, nil
		},
	}
	res, err := r.Run(context.Background(), p)
	if err != nil || res.Status != StatusPassed || !landed.Load() {
		t.Fatalf("Run = (%+v, %v), landed=%v; want passed + landed", res, err, landed.Load())
	}
	if reviewCalls.Load() != 4 || repairCalls.Load() != 1 {
		t.Fatalf("calls review=%d repair=%d; want 4 and 1", reviewCalls.Load(), repairCalls.Load())
	}
}

func TestRunWithFallbackAndRoundsStop(t *testing.T) {
	t.Parallel()
	routes := []agentconfig.Overlay{{Agent: "gemini"}, {Agent: "codex"}}
	var tried []string
	out, err := RunWithFallback(context.Background(), routes, func(_ context.Context, o agentconfig.Overlay) (StageOutcome, error) {
		tried = append(tried, o.Agent)
		if o.Agent == "gemini" {
			return StageOutcome{}, fmt.Errorf("quota: %w", ErrNextRoute)
		}
		return StageOutcome{Status: StatusPassed}, nil
	})
	if err != nil || out.Status != StatusPassed || len(tried) != 2 {
		t.Fatalf("RunWithFallback = (%+v, %v, %v); want fallback to codex", out, err, tried)
	}
	// Verify hitting MaxRounds stops with StopRounds.
	p := Pipeline{
		ID: "cap",
		Stages: []Stage{{
			ID: "review", Skill: "review",
			OnFail: &RepairLoop{MaxRounds: 2, Repair: Stage{ID: "fix", Skill: "fix"}},
		}},
	}
	r := Runner{Skill: func(_ context.Context, req ExecRequest) (StageOutcome, error) {
		if req.Stage.ID == "fix" {
			return StageOutcome{Status: StatusPassed}, nil
		}
		return StageOutcome{Status: StatusFailed, FindingsOpen: 1}, nil
	}}
	res, err := r.Run(context.Background(), p)
	if err != nil || res.Status != StatusFailed || res.StopReason != StopRounds {
		t.Fatalf("Run cap = (%+v, %v); want failed/%s", res, err, StopRounds)
	}
	if _, err := RunWithFallback(context.Background(), routes, func(_ context.Context, _ agentconfig.Overlay) (StageOutcome, error) {
		return StageOutcome{}, errors.New("hard error")
	}); err == nil {
		t.Fatal("expected non-retryable error to propagate")
	}
}
