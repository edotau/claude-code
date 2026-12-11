package workflow_test

import (
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/workflow"
)

func TestLoadRosterDirAllSevenAgents(t *testing.T) {
	agentsDir := filepath.Join("..", "..", "agents")
	roster := workflow.LoadRosterDir(agentsDir)
	for _, name := range []string{"claude", "codex", "copilot", "gemini", "opencode", "Explore", "Plan"} {
		entry, ok := roster.Lookup(name)
		if !ok || entry.Name != name {
			t.Fatalf("missing roster entry %q in %s", name, agentsDir)
		}
	}
	explore, _ := roster.Lookup("Explore")
	if !explore.EffectiveReadOnly() || explore.Model != "haiku" {
		t.Fatalf("Explore entry = %+v, want readOnly + haiku", explore)
	}
	gemini, _ := roster.Lookup("gemini")
	if !gemini.OmitClaudeMd || gemini.LeafPrompt() != "" {
		t.Fatalf("gemini wrapper = %+v, want OmitClaudeMd and empty LeafPrompt", gemini)
	}
}

func TestTierAbilitiesApplyToSpec(t *testing.T) {
	caps := workflow.ParseTierAbilities([]string{"code_mode", "fan_out"})
	spec := subagents.LaunchSpec{Route: route.Resolved{Runner: route.RunnerPi}}
	caps.ApplyToSpec(&spec)
	if !spec.Tools || len(spec.Abilities) != 2 || !spec.Abilities[0].Applied || !spec.Abilities[1].Applied {
		t.Fatalf("ApplyToSpec(pi) = %+v", spec)
	}
	cliSpec := subagents.LaunchSpec{Route: route.Resolved{Runner: route.RunnerCLI}}
	caps.ApplyToSpec(&cliSpec)
	if cliSpec.Abilities[0].Applied || !cliSpec.Abilities[1].Applied {
		t.Fatalf("ApplyToSpec(cli) = %+v, want code_mode unapplied and fan_out applied", cliSpec.Abilities)
	}
}
