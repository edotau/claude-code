package statusline

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/ansi"
)

func TestDecodeInputAndContextInvariants(t *testing.T) {
	if in, err := DecodeInput(nil); err != nil || in.ModelLabel() != "unknown" {
		t.Fatalf("DecodeInput(nil) = (%+v, %v)", in, err)
	}
	if in, err := ParseInput([]byte("  \n\t ")); err != nil || in.WorkspaceBasename() != "" {
		t.Fatalf("ParseInput blank = (%+v, %v)", in, err)
	}
	if _, err := ParseInput([]byte("{invalid")); err == nil {
		t.Fatal("ParseInput malformed JSON succeeded, want error")
	}

	raw := `{"model":{"id":"m-id","display_name":"Model X"},"workspace":{"project_dir":"/a/b/repo"},` +
		`"context_window":{"context_window_size":1000,"used_percentage":150}}`
	in, err := DecodeInput(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("DecodeInput valid: %v", err)
	}
	if in.ModelLabel() != "Model X" || in.WorkspaceBasename() != "repo" {
		t.Fatalf("ModelLabel=%q WorkspaceBasename=%q", in.ModelLabel(), in.WorkspaceBasename())
	}
	ctx := in.Context()
	if ctx.Pct != 100 || ctx.UsedTokens != 1500 {
		t.Fatalf("Context() = %+v, want Pct=100 and derived UsedTokens=1500", ctx)
	}
}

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

func TestReadStateAndRunIsolated(t *testing.T) {
	t.Setenv("COLUMNS", "120")
	t.Setenv("NO_COLOR", "1")
	dir := t.TempDir()
	st := Read(context.Background(), dir)
	if st.HasLedger || st.Proxy.Present || st.Proxy.Status != "off" {
		t.Fatalf("Read empty dir = %+v", st)
	}
	if err := os.WriteFile(filepath.Join(dir, "proxy.json"), []byte("{bad json"), 0o600); err != nil {
		t.Fatal(err)
	}
	st = Read(context.Background(), dir)
	if !st.Proxy.Present || st.Proxy.Alive || st.Proxy.Status != "down" {
		t.Fatalf("Read corrupt proxy.json = %+v", st)
	}

	var out bytes.Buffer
	err := Run(context.Background(), strings.NewReader(`{"model":{"id":"test-model"}}`), &out, dir)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(out.String(), "test-model") || !strings.Contains(out.String(), "proxy:down") {
		t.Fatalf("Run output = %q", out.String())
	}
}
