package copilot

import (
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
)

func TestDriverMetadataSessionConfigAndFleet(t *testing.T) {
	d := NewDriver("/bin/copilot")
	if d.Agent() != route.AgentCopilot || !slices.Equal(d.Runners(), []route.Runner{route.RunnerSDK, route.RunnerCLI}) {
		t.Fatalf("metadata = (%q, %v), want copilot/[sdk cli]", d.Agent(), d.Runners())
	}
	if _, err := NewDriver("").newClient(subagents.LaunchSpec{}); err == nil {
		t.Fatal("newClient with empty cliPath succeeded, want error")
	}
	spec := subagents.LaunchSpec{
		Workdir: "/tmp/work", SystemPrompt: "be concise", Tools: false,
		Route: route.Resolved{Model: "fixture-model", Effort: route.EffortMedium},
	}
	cfg := sessionConfig(spec)
	if cfg.Model != "fixture-model" || cfg.ReasoningEffort != "medium" || cfg.AvailableTools == nil || len(cfg.AvailableTools) != 0 {
		t.Fatalf("sessionConfig(tools=false) = %+v, want model/effort and empty allow-list", cfg)
	}
	if cfg.SystemMessage == nil || cfg.SystemMessage.Mode != "append" || cfg.SystemMessage.Content != "be concise" {
		t.Fatalf("SystemMessage = %+v, want append mode", cfg.SystemMessage)
	}
	bound := []subagents.AbilityPlan{{
		Ability: subagents.AbilityFanOut, Applied: true,
		Switch: &subagents.Switch{Kind: subagents.SwitchRPC, Name: fleetMethod, Value: "start"},
	}}
	if !fleetBound(bound) || fleetBound(nil) {
		t.Fatal("fleetBound did not distinguish applied fleet RPC switch")
	}
}
