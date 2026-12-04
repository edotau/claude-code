package meter_test

import (
	"math"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
)

func TestMicroUSDAndPricing(t *testing.T) {
	if got := meter.MicroUSD(1_500_000).FormatUSD(); got != "$1.50" {
		t.Fatalf("FormatUSD(1.50) = %q", got)
	}
	if got := meter.MicroUSD(123).FormatUSD(); got != "$0.000123" {
		t.Fatalf("FormatUSD(123) = %q", got)
	}
	if got := meter.MicroUSD(-2_000_000).FormatUSD(); got != "-$2.00" {
		t.Fatalf("FormatUSD(-2.00) = %q", got)
	}
	if got := meter.MicroUSD(math.MinInt64).FormatUSD(); got != "-$9223372036854.775808" {
		t.Fatalf("FormatUSD(MinInt64) = %q", got)
	}

	u := meter.Usage{
		InputTokens:      500_000,
		OutputTokens:     200_000,
		CacheReadTokens:  100_000,
		CacheWriteTokens: 50_000,
		ReasoningTokens:  50_000,
		Requests:         1,
	}
	if u.TotalTokens() != 850_000 {
		t.Fatalf("TotalTokens = %d, want 850000 (reasoning must not be double-counted)", u.TotalTokens())
	}

	price := meter.PriceRow{InputPerMTok: 3_000_000, OutputPerMTok: 10_000_000, ReasoningPerMTok: 20_000_000}
	if got := price.Cost(u); got != 4_000_000 {
		t.Fatalf("Cost = %d, want 4000000", got)
	}
	apiSpend := price.Spend(u, meter.BillingAPI, "p1")
	subSpend := price.Spend(u, meter.BillingSubscription, "p2")
	if apiSpend.USDMicros != 4_000_000 || apiSpend.ShadowMicros != 0 {
		t.Fatalf("api Spend = %+v", apiSpend)
	}
	if subSpend.USDMicros != 0 || subSpend.ShadowMicros != 4_000_000 {
		t.Fatalf("subscription Spend = %+v", subSpend)
	}
	sum := apiSpend.Add(subSpend)
	if sum.Billing != meter.BillingUnknown || sum.PriceRef != "" || sum.USDMicros != 4_000_000 || sum.ShadowMicros != 4_000_000 {
		t.Fatalf("mixed Spend.Add = %+v", sum)
	}
}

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

func TestRollupAndUsageKey(t *testing.T) {
	t1 := time.Date(2026, 12, 4, 23, 30, 0, 0, time.UTC)
	t2 := t1.Add(-time.Hour)
	r1 := meter.UsageRow{
		Timestamp: t1, Source: meter.SourceProxy, Provider: "anthropic", Profile: "work", Model: "sonnet",
		Billing: meter.BillingAPI, Usage: meter.Usage{InputTokens: 10, Requests: 1}, Spend: meter.Spend{USDMicros: 5},
	}
	r2 := r1
	r2.Timestamp = t2
	r2.Usage = meter.Usage{InputTokens: 20, Requests: 1}
	r2.Spend = meter.Spend{USDMicros: 7}

	key := r1.Key(nil)
	if key.Day != "2026-12-04" || key.Provider != "anthropic" {
		t.Fatalf("Key(nil) = %+v", key)
	}
	var base meter.Rollup
	ru := base.AddRow(r1).AddRow(r2)
	if !base.Usage.IsZero() || ru.Usage.InputTokens != 30 || ru.Spend.USDMicros != 12 {
		t.Fatalf("Rollup.AddRow = %+v", ru)
	}
	if !ru.FirstAt.Equal(t2) || !ru.LastAt.Equal(t1) {
		t.Fatalf("Rollup timestamps = (%v, %v), want (%v, %v)", ru.FirstAt, ru.LastAt, t2, t1)
	}
}
