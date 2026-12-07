package meter_test

import (
	"math"
	"testing"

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
