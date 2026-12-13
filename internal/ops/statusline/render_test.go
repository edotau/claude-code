package statusline

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/provider/routing/quota"
)

func TestResolveColumnsAndRenderWidthBudget(t *testing.T) {
	t.Setenv("COLUMNS", "95")
	if got := ResolveColumns(0); got != 95 {
		t.Fatalf("ResolveColumns(0) with COLUMNS=95 = %d", got)
	}
	if got := ResolveColumns(60); got != 60 {
		t.Fatalf("ResolveColumns(60) = %d", got)
	}
	t.Setenv("COLUMNS", "not-a-number")
	if got := ResolveColumns(0); got != DefaultColumns {
		t.Fatalf("ResolveColumns invalid COLUMNS = %d, want %d", got, DefaultColumns)
	}

	in := Input{
		Model:         ModelInput{DisplayName: "model-alpha"},
		Workspace:     WorkspaceInput{CurrentDir: "/tmp/demo-project"},
		ContextWindow: ContextWindowInput{ContextWindowSize: 1000, TotalInputTokens: 400},
		Cost:          CostInput{TotalCostUSD: 1.25},
	}
	st := State{Proxy: ProxyState{Present: true, Alive: true, Status: "up"}}
	plainTheme := ansi.Theme{Enabled: false, Palette: ansi.DefaultPalette()}
	for _, budget := range []int{120, 48, 20} {
		line := RenderWithTheme(in, st, budget, plainTheme)
		if strings.ContainsAny(line, "\r\n") {
			t.Fatalf("budget %d produced multiline output: %q", budget, line)
		}
		if got := ansi.VisibleLen(line); got > budget {
			t.Fatalf("budget %d exceeded: len=%d line=%q", budget, got, line)
		}
	}
}

func TestGradientEndpointLabels(t *testing.T) {
	t.Setenv("ANTHROPIC_BASE_URL", "")
	t.Setenv("AGY_LLM_GATEWAY_URL", "")
	t.Setenv("COPILOT_PROVIDER_BASE_URL", "")
	t.Setenv("OPENAI_BASE_URL", "")
	native := RenderGradient(Input{
		Model:     ModelInput{ID: "gemini-4-argon", DisplayName: "Orchestrator (Argon)"},
		Workspace: WorkspaceInput{CurrentDir: "/Users/test/worktrees/claude-code/lane-a"},
	}, false)
	if !strings.Contains(native, "gemini-4-argon") || strings.Contains(native, "agy") || strings.Contains(native, "google") {
		t.Fatalf("native statusline = %q, want bare model id without profile/provider", native)
	}

	t.Setenv("AGY_LLM_GATEWAY_URL", "http://127.0.0.1:18765/p/gemini-api")
	gapi := RenderGradient(Input{Model: ModelInput{ID: "gemini-4-argon-high"}}, false)
	if !strings.Contains(gapi, "gemini-4-argon-high") || strings.Contains(gapi, "gemini-api") || strings.Contains(gapi, "google") {
		t.Fatalf("google gemini-api statusline = %q, want model id only without profile/provider", gapi)
	}

	t.Setenv("AGY_LLM_GATEWAY_URL", "http://127.0.0.1:18765/p/gw-dev")
	dbxGW := RenderGradient(Input{Model: ModelInput{ID: "gemini-4-carbon"}}, false)
	if !strings.Contains(dbxGW, "system.ai.gemini-4-carbon") || strings.Contains(dbxGW, "gw-dev") || strings.Contains(dbxGW, "databricks") {
		t.Fatalf("ai-gateway statusline = %q, want full served model id without profile/provider", dbxGW)
	}

	cases := []struct {
		path, home, want string
	}{
		{"/Users/test", "/Users/test", "~"},
		{"/Users/test/.claude", "/Users/test", "~/.claude"},
		{"/Users/test/code/app", "/Users/test", "~/·/app"},
		{"/Users/test/worktrees/claude-code/lane-a", "/Users/test", "~/··/lane-a"},
		{"/Users/test/a/b/c/leaf", "/Users/test", "~/···/leaf"},
		{"/tmp/demo", "/Users/test", "/·/demo"},
		{"/", "/Users/test", "/"},
	}
	for _, tc := range cases {
		got := ShortPath(tc.path, tc.home)
		if got != tc.want || strings.Contains(got, "..") {
			t.Fatalf("ShortPath(%q, %q) = %q, want %q", tc.path, tc.home, got, tc.want)
		}
	}
}

func TestSevenDayWeeklyRemainingFormat(t *testing.T) {
	used := 53.0
	got := limitsSegment(Input{
		RateLimits: RateLimitsInput{
			SevenDay: &RateWindowInput{UsedPercentage: &used, ResetsAt: time.Now().Add(24 * time.Hour).Unix()},
		},
	})
	if got != "7d:47%" {
		t.Fatalf("limitsSegment(used=53%%) = %q, want 7d:47%%", got)
	}

	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:18765/p/ultra")
	qt, err := quota.NewTracker(filepath.Join(dir, "state", "providers", "quota.json"))
	if err != nil {
		t.Fatalf("quota.NewTracker: %v", err)
	}
	now := time.Now().UTC()
	_, err = qt.RecordSubscription(
		route.ProviderAnthropic.Login("ultra"),
		"claude-opus-4-7",
		meter.SubscriptionAnswer{
			Limits: meter.SubscriptionLimits{
				Schema:     1,
				ObservedAt: now,
				Status:     meter.SubscriptionAllowed,
				SevenDay: meter.SubscriptionWindow{
					Seen: true, Status: meter.SubscriptionAllowed, Utilization: 0.47, ResetAt: now.Add(48 * time.Hour),
				},
			},
		},
		meter.SubscriptionPolicy{},
		now,
	)
	if err != nil {
		t.Fatalf("RecordSubscription: %v", err)
	}
	snap := CollectSnapshot(Input{
		Model:         ModelInput{ID: "claude-opus-4-7"},
		ContextWindow: ContextWindowInput{ContextWindowSize: 200000, TotalInputTokens: 20000},
	}, false)
	if snap.Limits != "7d:53%" || strings.Contains(snap.Limits, "bill") {
		t.Fatalf("CollectSnapshot(routed ultra 47%% used).Limits = %q, want 7d:53%%", snap.Limits)
	}
}
