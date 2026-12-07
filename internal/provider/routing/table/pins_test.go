package table

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
)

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
