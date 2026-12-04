package table

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
)

func TestLoadJSONAndRotation(t *testing.T) {
	raw := []byte(`{
		"schema": 1,
		"tiers": {"standard": {"auto": [
			{"agent":"claude","provider":"databricks","model":"claude-sonnet-4"},
			{"agent":"codex","provider":"openai","model":"gpt-5"}
		]}},
		"pins": {
			"codex": {"provider":"openai","model":"gpt-5"},
			"claude": {"provider":"databricks","profile":"acct","model":"claude-sonnet-4"}
		},
		"fallbacks": {
			"claude": [{"provider":"anthropic","model":"claude-sonnet-4"}]
		}
	}`)
	tbl, err := LoadJSON(raw)
	if err != nil {
		t.Fatalf("LoadJSON() error = %v", err)
	}
	if tbl.DefaultPool() != route.PoolClaude {
		t.Fatalf("DefaultPool() = %q; want %q", tbl.DefaultPool(), route.PoolClaude)
	}
	entries := tbl.Entries(route.TierStandard, route.PoolDatabricks)
	if len(entries) != 2 || entries[0].Agent != route.AgentClaude || entries[1].Agent != route.AgentCodex {
		t.Fatalf("Entries(cursor 0) = %+v; want [claude, codex]", entries)
	}
	rotated := tbl.WithCursor(1)
	if tbl.Cursor() != 0 || rotated.Cursor() != 1 {
		t.Fatalf("cursors = orig %d, rotated %d; want 0, 1", tbl.Cursor(), rotated.Cursor())
	}
	rotEntries := rotated.Entries(route.TierStandard, route.PoolAuto)
	if len(rotEntries) != 2 || rotEntries[0].Agent != route.AgentCodex || rotEntries[1].Agent != route.AgentClaude {
		t.Fatalf("Entries(cursor 1) = %+v; want [codex, claude]", rotEntries)
	}
	pins := tbl.Pins()
	if len(pins) != 2 || pins[0].Agent != route.AgentClaude || pins[1].Agent != route.AgentCodex {
		t.Fatalf("Pins() = %+v; want sorted [claude, codex]", pins)
	}
	fbs := tbl.Fallbacks(route.AgentClaude)
	fbs[0].Model = "mutated"
	if again := tbl.Fallbacks(route.AgentClaude); again[0].Model != "claude-sonnet-4" {
		t.Fatalf("Fallbacks() aliased internal slice: got %+v", again)
	}
}

func TestWithPinsImmutabilityAndNilSafety(t *testing.T) {
	var nilTbl *Table
	if nilTbl.DefaultPool() != route.PoolAuto || nilTbl.Cursor() != 0 || nilTbl.Entries(route.TierFast, route.PoolAuto) != nil {
		t.Fatal("nil Table defaults mismatch")
	}
	if _, ok := nilTbl.Pin(route.AgentClaude); ok || nilTbl.Pins() != nil || nilTbl.Fallbacks(route.AgentClaude) != nil {
		t.Fatal("nil Table pin/fallback reads should be empty")
	}
	in := map[route.AgentID]Pin{
		route.AgentClaude: {Provider: route.ProviderAnthropic, Model: "claude-sonnet-4"},
	}
	tbl, err := nilTbl.WithPins(in)
	if err != nil {
		t.Fatalf("WithPins() error = %v", err)
	}
	in[route.AgentCodex] = Pin{Provider: route.ProviderOpenAI, Model: "gpt-5"}
	if pin, ok := tbl.Pin(route.AgentClaude); !ok || pin.Agent != route.AgentClaude {
		t.Fatalf("Pin(claude) = %+v, %v; want filled agent", pin, ok)
	}
	if _, ok := tbl.Pin(route.AgentCodex); ok {
		t.Fatal("WithPins retained caller map")
	}
	if _, err := tbl.WithPins(map[route.AgentID]Pin{
		route.AgentClaude: {Agent: route.AgentCodex, Provider: route.ProviderOpenAI, Model: "gpt-5"},
	}); err == nil {
		t.Fatal("WithPins(mismatched agent) = nil; want error")
	}
}

func TestLoadJSONRejectsInvalid(t *testing.T) {
	bad := [][]byte{
		[]byte(""),
		[]byte("[]"),
		[]byte(`{"schema":2}`),
		[]byte(`{"pool":"bogus"}`),
		[]byte(`{"tiers":{"bogus":{"auto":[]}}}`),
		[]byte(`{"pins":{"claude":{"provider":"bad","model":"m"}}}`),
		[]byte(`{"fallbacks":{"claude":[{"agent":"codex","provider":"openai","model":"gpt-5"}]}}`),
	}
	for i, raw := range bad {
		if _, err := LoadJSON(raw); err == nil {
			t.Errorf("case %d: LoadJSON(%s) = nil; want error", i, raw)
		}
	}
}
