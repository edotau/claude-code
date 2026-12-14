package workflow_test

import (
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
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

func TestTierAbilitiesAbilityPlans(t *testing.T) {
	caps := workflow.ParseTierAbilities([]string{"code_mode", "fan_out"})
	pi := caps.AbilityPlans(route.RunnerPi)
	if !caps.Tools || len(pi) != 2 || !pi[0].Applied || !pi[1].Applied {
		t.Fatalf("AbilityPlans(pi) = %+v", pi)
	}
	cli := caps.AbilityPlans(route.RunnerCLI)
	if cli[0].Applied || !cli[1].Applied {
		t.Fatalf("AbilityPlans(cli) = %+v, want code_mode unapplied and fan_out applied", cli)
	}
}
