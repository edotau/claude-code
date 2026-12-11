package usage

import (
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/store/ledger"
)

func TestRollupByRunnerMetrics(t *testing.T) {
	now := time.Now().UTC()
	dispatches := []subagents.Dispatch{
		{ID: "d-pi-1", Time: now, Status: status.DispatchOK, Route: route.Resolved{Agent: route.AgentClaude, Provider: route.ProviderDatabricks, Runner: route.RunnerPi}, DurationMS: 1200},
		{ID: "d-pi-2", Time: now, Status: status.DispatchOK, Route: route.Resolved{Agent: route.AgentClaude, Provider: route.ProviderDatabricks, Runner: route.RunnerPi}, DurationMS: 2400},
		{ID: "d-serve-1", Time: now, Status: status.DispatchFailed, Route: route.Resolved{Agent: route.AgentOpencode, Provider: route.ProviderDatabricks, Runner: route.RunnerServe}, DurationMS: 5000, Usage: meter.Usage{InputTokens: 500, OutputTokens: 100}},
	}
	rows := []meter.UsageRow{
		{Dispatch: ids.DispatchID("d-pi-1"), Try: 1, Billing: meter.BillingAPI, DurationMS: 900, Usage: meter.Usage{InputTokens: 200, CacheReadTokens: 800, OutputTokens: 100}, Spend: meter.Spend{USDMicros: 1500}},
		{Dispatch: ids.DispatchID("d-pi-2"), Try: 2, Billing: meter.BillingAPI, DurationMS: 1800, Usage: meter.Usage{InputTokens: 300, CacheReadTokens: 700, OutputTokens: 200}, Spend: meter.Spend{USDMicros: 2500}},
	}
	got := RollupByRunner(dispatches, rows, ledger.Filter{Since: now.Add(-time.Hour)})
	if len(got) != 2 || got[0].Runner != "pi" || got[1].Runner != "serve" {
		t.Fatalf("unexpected runners: %+v", got)
	}
	pi := got[0]
	if pi.Dispatches != 2 || pi.Resolved != 2 || pi.PassAt1Pct != 50 || pi.RetryPct != 50 || pi.CacheHitPct != 75 {
		t.Fatalf("pi metrics = %+v", pi)
	}
	if pi.TokensPerResolved != 1150 || pi.DurationP50MS != 1200 || pi.DurationP95MS != 2400 || pi.HopP50MS != 900 {
		t.Fatalf("pi latency/tokens = %+v", pi)
	}
	tbl := FormatRunnerTable(got, 80, ansi.Theme{})
	if !strings.Contains(tbl, "PASS@1") || !strings.Contains(tbl, "pi") {
		t.Fatalf("unexpected runner table:\n%s", tbl)
	}
}
