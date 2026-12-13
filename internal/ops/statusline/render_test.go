package statusline

import (
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/ansi"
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
	native := RenderGradient(Input{Model: ModelInput{DisplayName: "Orchestrator (Argon)"}}, false)
	if !strings.Contains(native, "✦ agy (google)") {
		t.Fatalf("native agy statusline = %q, want ✦ agy (google)", native)
	}
	t.Setenv("AGY_LLM_GATEWAY_URL", "http://127.0.0.1:18765/p/gemini-api")
	gapi := RenderGradient(Input{Model: ModelInput{ID: "gemini-4-argon-high"}}, false)
	if !strings.Contains(gapi, "✦⚿ gemini-api (google)") {
		t.Fatalf("google gemini-api statusline = %q, want ✦⚿ gemini-api (google)", gapi)
	}
	t.Setenv("AGY_LLM_GATEWAY_URL", "http://127.0.0.1:18765/p/gw-dev")
	dbxGW := RenderGradient(Input{Model: ModelInput{ID: "gemini-4-carbon"}}, false)
	if !strings.Contains(dbxGW, "◆ gw-dev (databricks)") {
		t.Fatalf("databricks ai-gateway statusline = %q, want ◆ gw-dev (databricks)", dbxGW)
	}
}
