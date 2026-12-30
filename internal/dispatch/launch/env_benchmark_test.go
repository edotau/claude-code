package launch

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
)

var (
	benchWiring wiring
	benchPlan   Plan
)

// BenchmarkCopilotLaunchAuto measures copilotLaunch dropping --reasoning-effort on Copilot's auto model.
func BenchmarkCopilotLaunchAuto(b *testing.B) {
	baseFlags := []string{"--reasoning-effort", "high", "--allow-tool", "shell(git:*)"}
	target := Target{
		Agent: route.AgentCopilot,
		Args:  []string{"-p", "inspect repo", "--model", "auto", "--", "--model", "ignored"},
	}
	parent := []string{"PATH=/usr/bin", "COPILOT_HOME=/Users/test/.copilot"}
	b.ReportAllocs()
	for b.Loop() {
		w := wiring{flags: baseFlags}
		benchWiring = copilotLaunch(w, target, parent)
	}
}

// BenchmarkCopilotLaunchExplicit measures copilotLaunch when an explicit model is set via env and CLI flags.
func BenchmarkCopilotLaunchExplicit(b *testing.B) {
	baseFlags := []string{"--model", "gpt-5", "--reasoning-effort", "high"}
	target := Target{
		Agent: route.AgentCopilot,
		Args:  []string{"-p", "inspect repo", "--silent"},
	}
	parent := []string{"PATH=/usr/bin", "COPILOT_HOME=/Users/test/.copilot"}
	b.ReportAllocs()
	for b.Loop() {
		w := wiring{flags: baseFlags, vars: []envVar{{"COPILOT_MODEL", "gpt-5"}}}
		benchWiring = copilotLaunch(w, target, parent)
	}
}

// BenchmarkBuildCopilotAuto measures end-to-end launch.Build for an own-login Copilot auto-model launch.
func BenchmarkBuildCopilotAuto(b *testing.B) {
	target := Target{
		Agent:        route.AgentCopilot,
		Bin:          "copilot",
		Effort:       route.EffortHigh,
		CopilotFlags: []string{"--deny-tool", "shell(sudo:*)"},
		Args:         []string{"-p", "hello"},
	}
	parent := []string{"PATH=/usr/bin", "COPILOT_HOME=/Users/test/.copilot"}
	b.ReportAllocs()
	for b.Loop() {
		var err error
		benchPlan, err = Build(target, Access{}, parent)
		if err != nil {
			b.Fatal(err)
		}
	}
}
