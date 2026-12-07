package meter_test

import (
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
)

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
