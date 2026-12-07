package meter_test

import (
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
)

func TestLimitBudgetAndContext(t *testing.T) {
	if !meter.BudgetContract.Valid() || meter.BudgetContract.Writable() || !meter.BudgetTokens.Writable() {
		t.Fatal("BudgetContract must be Valid but not Writable")
	}
	if meter.BudgetSpend.Unit() != "usd_micros" || meter.BudgetDeadline.Unit() != "seconds" {
		t.Fatal("unexpected Budget.Unit values")
	}

	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	lim := meter.Limit{Name: "daily", Budget: meter.BudgetTokens, Scope: meter.ScopeDay, Ceiling: 1000, WarnAt: 800, Action: meter.ActionReport}
	warn := lim.Eval(850, now, now.Add(time.Hour))
	if !warn.Warning || warn.Exceeded || warn.Remaining != 150 {
		t.Fatalf("warn Eval = %+v", warn)
	}
	if _, ok := warn.Hit(now); ok {
		t.Fatal("non-exceeded LimitEval should not produce LimitHit")
	}

	over := lim.Eval(1200, now, now.Add(time.Hour))
	hit, ok := over.Hit(now)
	if !over.Exceeded || over.Warning || over.Remaining != 0 || !ok || hit.Unit != "tokens" || hit.Observed != 1200 {
		t.Fatalf("exceeded Eval/Hit = (%+v, %+v, %v)", over, hit, ok)
	}

	if (meter.Context{WindowTokens: 0, UsedTokens: 100}).ComputePct() != 0 {
		t.Fatal("unknown window should report 0%")
	}
	if (meter.Context{WindowTokens: 100, UsedTokens: 150}).ComputePct() != 100 {
		t.Fatal("Context.ComputePct should clamp at 100")
	}
}
