package meter_test

import (
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
)

var (
	benchPrice = meter.PriceRow{
		Model:             "claude-opus-4-6",
		Provider:          "anthropic",
		InputPerMTok:      15_000_000,
		OutputPerMTok:     75_000_000,
		CacheReadPerMTok:  1_500_000,
		CacheWritePerMTok: 18_750_000,
		Tiers: []meter.PriceTier{
			{AbovePromptTokens: 200_000, InputPerMTok: 30_000_000, OutputPerMTok: 112_500_000, CacheReadPerMTok: 3_000_000, CacheWritePerMTok: 37_500_000},
		},
	}
	benchUsage = meter.Usage{
		InputTokens:      42_000,
		OutputTokens:     8_500,
		ReasoningTokens:  2_000,
		CacheReadTokens:  180_000,
		CacheWriteTokens: 12_000,
		Requests:         1,
	}
	benchUsageRow = meter.UsageRow{
		Timestamp: time.Date(2026, 12, 11, 9, 30, 0, 0, time.UTC),
		Agent:     "claude",
		Provider:  "ai-gateway",
		Profile:   "gw-prod",
		Model:     "claude-sonnet-4-6",
		Billing:   meter.BillingAPI,
		Usage:     benchUsage,
	}
	benchMicros = []meter.MicroUSD{0, 1_500_000, 123, -2_000_000, 42_750_100}
)

func BenchmarkMicroUSDFormatUSD(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		for _, m := range benchMicros {
			if s := m.FormatUSD(); s == "" {
				b.Fatal("empty")
			}
		}
	}
}

func BenchmarkPriceRowCost(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if c := benchPrice.Cost(benchUsage); c <= 0 {
			b.Fatalf("cost = %d", c)
		}
	}
}

func BenchmarkUsageRowKey(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if k := benchUsageRow.Key(time.UTC); k.Day != "2026-12-11" {
			b.Fatalf("day = %q", k.Day)
		}
	}
}
