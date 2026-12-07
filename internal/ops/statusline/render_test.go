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
