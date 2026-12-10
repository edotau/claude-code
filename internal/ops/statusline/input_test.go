package statusline

import (
	"strings"
	"testing"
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

func TestAntigravityStatuslinePayload(t *testing.T) {
	raw := `{"model":{"id":"gemini-4-argon","display_name":"Orchestrator (Argon)"},` +
		`"workspace":{"current_dir":"/Users/edotau/.claude"},` +
		`"cost":{"total_usd":1.25},` +
		`"quota":{"flash":{"remaining_fraction":0.8,"reset_time":"2026-12-10T12:00:00Z"},` +
		`"pro":{"remaining_fraction":0.25,"reset_in_seconds":3600}}}`
	in, err := ParseInput([]byte(raw))
	if err != nil {
		t.Fatalf("ParseInput agy: %v", err)
	}
	if in.Cost.EffectiveUSD() != 1.25 {
		t.Fatalf("EffectiveUSD = %v, want 1.25", in.Cost.EffectiveUSD())
	}
	if in.RateLimits.SevenDay == nil || in.RateLimits.SevenDay.UsedPercentage == nil {
		t.Fatalf("RateLimits.SevenDay nil for agy quota")
	}
	if got := *in.RateLimits.SevenDay.UsedPercentage; got < 74.9 || got > 75.1 || in.RateLimits.SevenDay.ResetsAt == 0 {
		t.Fatalf("SevenDay = %+v (used=%v), want 75%% and non-zero ResetsAt", in.RateLimits.SevenDay, got)
	}
}
