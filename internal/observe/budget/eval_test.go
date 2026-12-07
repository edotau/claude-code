package budget_test

import (
	"context"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/observe/budget"
)

type stubUsageSource struct {
	usage meter.Usage
	spend meter.Spend
	calls int
}

func (s *stubUsageSource) Totals(_ context.Context, _, _ time.Time, _, _ string) (meter.Usage, meter.Spend, error) {
	s.calls++
	return s.usage, s.spend, nil
}

func TestEvaluateLimitsAndValidation(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	if empty, err := budget.Evaluate(ctx, nil, nil, now); err != nil || len(empty) != 0 {
		t.Fatalf("empty Evaluate = (%v, %v), want empty nil", empty, err)
	}

	src := &stubUsageSource{
		usage: meter.Usage{InputTokens: 600, OutputTokens: 250, CacheReadTokens: 150, ReasoningTokens: 50},
		spend: meter.Spend{USDMicros: 500_000, ShadowMicros: 9_000_000},
	}
	limits := []meter.Limit{
		{Name: "tok", Budget: meter.BudgetTokens, Scope: meter.ScopeDay, Ceiling: 1000},
		{Name: "out", Budget: meter.BudgetOutput, Scope: meter.ScopeWeek, Ceiling: 300, WarnAt: 200},
		{Name: "usd", Budget: meter.BudgetSpend, Scope: meter.ScopeMonth, Ceiling: 1_000_000},
	}
	evals, err := budget.Evaluate(ctx, limits, src, now)
	if err != nil || len(evals) != 3 || src.calls != 3 {
		t.Fatalf("Evaluate = (%d evals, calls=%d, err=%v)", len(evals), src.calls, err)
	}
	if !evals[0].Exceeded || evals[0].Used != 1000 || evals[0].Limit.Action != meter.ActionReport {
		t.Fatalf("token eval = %+v", evals[0])
	}
	if !evals[1].Warning || evals[1].Exceeded || evals[1].Used != 250 {
		t.Fatalf("output eval = %+v", evals[1])
	}
	if evals[2].Used != 500_000 || evals[2].Exceeded {
		t.Fatalf("spend eval should count charged USDMicros only: %+v", evals[2])
	}
}

func TestEvaluateRejectsInvalidInputs(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	valid := []meter.Limit{{Name: "ok", Budget: meter.BudgetTokens, Scope: meter.ScopeDay, Ceiling: 10}}

	if _, err := budget.Evaluate(context.Background(), valid, nil, now); err == nil {
		t.Fatal("expected error for nil UsageSource")
	}
	badScope := []meter.Limit{{Name: "s", Budget: meter.BudgetTokens, Scope: meter.ScopeDispatch, Ceiling: 10}}
	if _, err := budget.Evaluate(context.Background(), badScope, &stubUsageSource{}, now); err == nil {
		t.Fatal("expected error for unsupported scope")
	}
	badBudget := []meter.Limit{{Name: "b", Budget: meter.BudgetDeadline, Scope: meter.ScopeDay, Ceiling: 10}}
	if _, err := budget.Evaluate(context.Background(), badBudget, &stubUsageSource{}, now); err == nil {
		t.Fatal("expected error for unsupported budget")
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := budget.Evaluate(canceled, valid, &stubUsageSource{}, now); err == nil {
		t.Fatal("expected error for canceled context")
	}
}
