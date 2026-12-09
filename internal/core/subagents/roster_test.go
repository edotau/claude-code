package subagents

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
)

func TestRosterValidateAndApplyDefaults(t *testing.T) {
	entry := RosterEntry{
		Name: "claude", Description: "General worker", Model: "sonnet",
		Provider: "databricks", Pool: "databricks", MaxTurns: 250, ReadOnly: true,
	}
	if probs := entry.Validate(); len(probs) != 0 {
		t.Fatalf("Validate = %v, want empty", probs)
	}
	var b Brief
	entry.ApplyDefaults(&b)
	if b.Route.Agent != route.AgentClaude || b.Route.Model != "sonnet" || b.Route.Provider != "databricks" ||
		b.Route.Pool != "databricks" || !b.ReadOnly {
		t.Fatalf("ApplyDefaults = %+v", b)
	}
	explicit := Brief{Route: route.Overlay{Model: "opus"}, Owns: []string{"a.go"}}
	entry.ApplyDefaults(&explicit)
	if explicit.Route.Model != "opus" || explicit.ReadOnly {
		t.Fatalf("ApplyDefaults overwrote explicit caller fields: %+v", explicit)
	}
	wrapper := RosterEntry{Name: "gemini", Description: "Wrapper", Model: "haiku", OmitClaudeMd: true}
	var wb Brief
	wrapper.ApplyDefaults(&wb)
	if wb.Route.Agent != route.AgentGemini || wb.Route.Model != "" || wb.AgentType != "gemini" {
		t.Fatalf("wrapper ApplyDefaults = %+v", wb)
	}
	roster := Roster{{Name: "Explore", Description: "Scout"}, wrapper}
	if got, ok := roster.Lookup("explore"); !ok || got.Name != "Explore" {
		t.Fatalf("Roster.Lookup(explore) = (%+v, %v)", got, ok)
	}
	if _, ok := roster.Lookup("missing"); ok {
		t.Fatal("Roster.Lookup(missing) = true, want false")
	}
	explore := RosterEntry{Name: "Explore", Description: "Scout", DisallowedTools: []string{"Write", "Edit", "Agent"}}
	if !explore.EffectiveReadOnly() {
		t.Fatal("Explore EffectiveReadOnly() = false, want true")
	}
	var eb Brief
	explore.ApplyDefaults(&eb)
	if !eb.ReadOnly || eb.AgentType != "Explore" {
		t.Fatalf("Explore ApplyDefaults = %+v, want ReadOnly=true", eb)
	}
}
