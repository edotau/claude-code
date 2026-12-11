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

func TestRosterPromptsAndApplyToSpec(t *testing.T) {
	claude := RosterEntry{
		Name: "claude", Description: "Worker", MaxTurns: 250, DisallowedTools: []string{"Agent"},
		SystemPrompt: "# claude\n\n## Role\nWork.\n\n## Relay Dispatch\nRelay only.\n\n## Report Contract\nDone.",
	}
	if got := claude.LeafPrompt(); got != "# claude\n\n## Role\nWork.\n\n## Report Contract\nDone." {
		t.Fatalf("LeafPrompt = %q", got)
	}
	wrapper := RosterEntry{Name: "codex", Description: "Wrapper", OmitClaudeMd: true, SystemPrompt: "Relay"}
	roster := Roster{claude, wrapper}
	if got := wrapper.WorkerPrompt(roster, false); got != "" {
		t.Fatalf("wrapper WorkerPrompt(false) = %q, want empty", got)
	}
	if got := wrapper.WorkerPrompt(roster, true); got != claude.LeafPrompt() {
		t.Fatalf("wrapper WorkerPrompt(true) = %q, want claude leaf prompt", got)
	}
	var spec LaunchSpec
	claude.ApplyToSpec(&spec, roster, false)
	if spec.AgentType != "claude" || spec.MaxTurns != 250 || len(spec.DisallowedTools) != 1 || spec.SystemPrompt != claude.LeafPrompt() {
		t.Fatalf("ApplyToSpec(claude) = %+v", spec)
	}
	var wspec LaunchSpec
	wrapper.ApplyToSpec(&wspec, roster, true)
	if wspec.AgentType != "codex" || wspec.SystemPrompt != claude.LeafPrompt() || wspec.MaxTurns != 0 {
		t.Fatalf("ApplyToSpec(wrapper) = %+v", wspec)
	}
	full := RosterEntry{
		Name: "claude", Description: "Worker",
		SystemPrompt: "# claude\n\n## Role\nWork.\n~~~md\n```\n## Keep Tilde Fence\n~~~\n\n## Invocation\nSkip.\n\n## Invocation Extra\nKeep.\n\n## Owns\nKeep.\n\n## Relay Dispatch ##\nSkip.\n\n## Report Contract\nDone.",
	}
	wantFull := "# claude\n\n## Role\nWork.\n~~~md\n```\n## Keep Tilde Fence\n~~~\n\n## Invocation Extra\nKeep.\n\n## Owns\nKeep.\n\n## Report Contract\nDone."
	if got := full.LeafPrompt(); got != wantFull {
		t.Fatalf("LeafPrompt = %q, want %q", got, wantFull)
	}
}
