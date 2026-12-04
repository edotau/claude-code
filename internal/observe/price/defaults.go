package price

import (
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
)

// DefaultTable returns standard base-tier list rates effective from the 2026-12-04 snapshot, not historical prices.
func DefaultTable() *Table {
	// Wildcard list rates exclude tiers, tools and fast/batch modes; load serving-platform prices separately.
	return NewTable([]meter.PriceRow{
		// https://platform.claude.com/docs/en/about-claude/pricing (standard, 5-minute cache writes).
		defaultRow("claude-fable-5-2", 8_000_000, 40_000_000, 200_000, 10_000_000),
		defaultRow("claude-opus-5-5", 4_000_000, 20_000_000, 200_000, 5_000_000),
		defaultRow("claude-sonnet-5-5", 2_000_000, 10_000_000, 100_000, 2_500_000),
		defaultRow("claude-haiku-5-5", 100_000, 500_000, 10_000, 125_000),
		// https://developers.openai.com/api/docs/pricing (standard, 30-minute cache writes).
		defaultRow("gpt-6-astra", 10_000_000, 50_000_000, 1_000_000, 12_500_000),
		defaultRow("gpt-6-1-sol", 2_000_000, 10_000_000, 100_000, 2_500_000),
		// https://ai.google.dev/gemini-api/docs/pricing (standard from December 1, implicit caching only).
		defaultRow("gemini-4-argon", 4_000_000, 20_000_000, 200_000, 0),
	})
}

func defaultRow(model string, input, output, read, write meter.MicroUSD) meter.PriceRow {
	return meter.PriceRow{
		Model: model, Currency: "USD", EffectiveFrom: time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC),
		InputPerMTok: input, OutputPerMTok: output, CacheReadPerMTok: read, CacheWritePerMTok: write,
	}
}
