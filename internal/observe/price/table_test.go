package price_test

import (
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/observe/price"
)

func TestLoadJSONLookupAndComputeSpend(t *testing.T) {
	doc := []byte(`{
		"schema": 1,
		"rows": [
			{"model":"acme_alpha","provider":"","effective_from":"2026-01-01T00:00:00Z","input":1000000,"output":2000000},
			{"model":"acme_alpha","provider":"","effective_from":"2026-06-01T00:00:00Z","input":500000,"output":1000000},
			{"model":"acme_alpha","provider":"cloud","effective_from":"2026-01-01T00:00:00Z","input":3000000,"output":6000000}
		]
	}`)
	tbl, err := price.LoadJSON(doc)
	if err != nil {
		t.Fatalf("LoadJSON: %v", err)
	}

	before := time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC)
	if _, ok := tbl.Lookup("cloud", "acme-alpha", before); ok {
		t.Fatal("expected no match before effective date")
	}
	// Route prefixes, separators and -latest suffix normalize to the canonical model key.
	mid := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	row, ok := tbl.Lookup("other", "agent@acct/acme.alpha-latest", mid)
	if !ok || row.InputPerMTok != 500_000 {
		t.Fatalf("wildcard lookup = (%+v, %v), want input=500000", row, ok)
	}
	provRow, ok := tbl.Lookup("CLOUD", "route:acme_alpha", mid)
	if !ok || provRow.InputPerMTok != 3_000_000 {
		t.Fatalf("provider lookup = (%+v, %v), want input=3000000", provRow, ok)
	}

	u := meter.Usage{InputTokens: 500_000, OutputTokens: 250_000, Requests: 1}
	api := tbl.ComputeSpend("other", "acme-alpha", meter.BillingAPI, u, mid)
	if api.USDMicros != 500_000 || api.ShadowMicros != 0 || !strings.HasPrefix(api.PriceRef, "table:") {
		t.Fatalf("api ComputeSpend = %+v", api)
	}
	sub := tbl.ComputeSpend("other", "acme-alpha", meter.BillingSubscription, u, mid)
	if sub.USDMicros != 0 || sub.ShadowMicros != 500_000 {
		t.Fatalf("subscription ComputeSpend = %+v", sub)
	}
	missing := tbl.ComputeSpend("other", "unpriced-model", meter.BillingAPI, u, mid)
	if !missing.Estimated || missing.PriceRef != "" {
		t.Fatalf("unpriced ComputeSpend = %+v, want estimated with empty PriceRef", missing)
	}
	fable := price.DefaultTable().ComputeSpend("ai-gateway", "system.ai.claude-fable-5-2-pre-efs-zdr", meter.BillingAPI, u,
		time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC))
	if fable.USDMicros != 14_000_000 || fable.Estimated || fable.PriceRef == "" {
		t.Fatalf("ai-gateway fable ComputeSpend = %+v, want 14_000_000 micros", fable)
	}
}

func TestLoadJSONRejectsMalformedInput(t *testing.T) {
	if (*price.Table)(nil).ComputeSpend("p", "m", meter.BillingFree, meter.Usage{InputTokens: 10}, time.Now()).Estimated {
		t.Fatal("free unpriced usage on nil table must not be marked estimated")
	}
	if price.DefaultTable() == nil {
		t.Fatal("DefaultTable returned nil")
	}

	cases := []struct {
		name string
		data string
	}{
		{"invalid-json", `{`},
		{"bad-schema", `{"schema":2,"rows":[]}`},
		{"missing-output", `[{"model":"m","effective_from":"2026-01-01T00:00:00Z","input":100}]`},
		{"null-field", `[{"model":"m","effective_from":"2026-01-01T00:00:00Z","input":100,"output":null}]`},
		{"unknown-field", `[{"model":"m","effective_from":"2026-01-01T00:00:00Z","input":100,"output":100,"extra":1}]`},
		{"negative-rate", `[{"model":"m","effective_from":"2026-01-01T00:00:00Z","input":-1,"output":100}]`},
		{"bad-currency", `[{"model":"m","effective_from":"2026-01-01T00:00:00Z","input":1,"output":1,"currency":"EUR"}]`},
		{"duplicate-row", `[{"model":"m","effective_from":"2026-01-01T00:00:00Z","input":1,"output":1},{"model":"m","effective_from":"2026-01-01T00:00:00Z","input":2,"output":2}]`},
	}
	for _, tc := range cases {
		if _, err := price.LoadJSON([]byte(tc.data)); err == nil {
			t.Fatalf("LoadJSON(%s) unexpectedly succeeded", tc.name)
		}
	}
}
