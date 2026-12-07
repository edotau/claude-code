package budget

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
)

// UsageSource supplies settled totals over [since, until); empty provider/profile filters mean all.
type UsageSource interface {
	Totals(ctx context.Context, since, until time.Time, provider, profile string) (meter.Usage, meter.Spend, error)
}

// Evaluate reports calendar token/money limits in declaration order, always with ActionReport on the returned copy.
func Evaluate(ctx context.Context, limits []meter.Limit, src UsageSource, now time.Time) ([]meter.LimitEval, error) {
	out := make([]meter.LimitEval, 0, len(limits))
	if len(limits) == 0 {
		return out, nil
	}
	if src == nil {
		return nil, errors.New("evaluate limits: nil usage source")
	}
	for _, limit := range limits {
		if err := validateLimit(limit); err != nil {
			return nil, err
		}
	}
	for _, limit := range limits {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		start, end := WindowFor(limit.Scope, now)
		u, spend, err := src.Totals(ctx, start, end, limit.Provider, limit.Profile)
		if err != nil {
			return nil, fmt.Errorf("evaluate limit %q: %w", limit.Name, err)
		}
		limit.Action = meter.ActionReport
		out = append(out, limit.Eval(Measured(limit.Budget, u, spend), start, end))
	}
	return out, nil
}

func validateLimit(limit meter.Limit) error {
	switch limit.Scope {
	case meter.ScopeDay, meter.ScopeWeek, meter.ScopeMonth:
	default:
		return fmt.Errorf("limit %q: scope %q needs a scoped usage source", limit.Name, limit.Scope)
	}
	switch limit.Budget {
	case meter.BudgetTokens, meter.BudgetContract, meter.BudgetOutput, meter.BudgetCost, meter.BudgetSpend:
		return nil
	default:
		return fmt.Errorf("limit %q: budget %q cannot be measured from usage totals", limit.Name, limit.Budget)
	}
}

// Measured reads the amount a limit of kind counts from usage u and its spend.
func Measured(kind meter.Budget, u meter.Usage, spend meter.Spend) int64 {
	switch kind {
	case meter.BudgetCost, meter.BudgetSpend:
		return int64(spend.USDMicros) // Subscription shadow cost is not charged spend.
	case meter.BudgetOutput:
		return u.OutputTokens
	default:
		return u.TotalTokens() // Reasoning is already included in output.
	}
}
