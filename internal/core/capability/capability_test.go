package capability_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/route"
)

func TestAppliesToAndEnums(t *testing.T) {
	if !capability.KindCLI.Valid() || capability.Kind("unknown").Valid() {
		t.Fatal("Kind.Valid failed on known/unknown values")
	}
	if !capability.AccessRead.Valid() || capability.Access("admin").Valid() {
		t.Fatal("Access.Valid failed on known/unknown values")
	}
	if !capability.TransportStdio.Valid() || capability.Transport("ws").Valid() {
		t.Fatal("Transport.Valid failed on known/unknown values")
	}

	mcp := capability.Capability{ID: "mcp-1", Kind: capability.KindMCP, Access: capability.AccessRead, Enabled: true}
	if !mcp.AppliesTo(route.AgentClaude, route.RunnerCLI) || !mcp.AppliesTo(route.AgentGemini, route.RunnerSDK) {
		t.Fatal("default MCP capability should apply to CLI and SDK runners")
	}
	if mcp.AppliesTo(route.AgentClaude, route.RunnerPi) || mcp.AppliesTo(route.AgentClaude, route.RunnerHTTP) {
		t.Fatal("default MCP capability should not apply to pi or http runners")
	}

	ext := capability.Capability{ID: "ext-1", Kind: capability.KindExtension, Enabled: true}
	if !ext.AppliesTo(route.AgentCodex, route.RunnerServe) || ext.AppliesTo(route.AgentCodex, route.RunnerSDK) {
		t.Fatal("default extension capability should apply to serve but not sdk")
	}

	scoped := capability.Capability{
		ID:      "scoped",
		Kind:    capability.KindMCP,
		Runners: []route.Runner{route.RunnerHTTP},
		Agents:  []route.AgentID{route.AgentClaude},
		Enabled: true,
	}
	if !scoped.AppliesTo(route.AgentClaude, route.RunnerHTTP) {
		t.Fatal("explicit Runners should replace kind defaults")
	}
	if scoped.AppliesTo(route.AgentClaude, route.RunnerCLI) || scoped.AppliesTo(route.AgentCodex, route.RunnerHTTP) {
		t.Fatal("explicit Runners/Agents should reject non-matching targets")
	}

	disabled := mcp
	disabled.Enabled = false
	if disabled.AppliesTo(route.AgentClaude, route.RunnerCLI) {
		t.Fatal("disabled capability must not apply")
	}
	if mcp.AppliesTo(route.AgentID("bogus"), route.RunnerCLI) || mcp.AppliesTo(route.AgentClaude, route.RunnerAuto) {
		t.Fatal("invalid agent or non-concrete runner must not apply")
	}
}

func TestSetLookupAndFilter(t *testing.T) {
	set := capability.Set{
		Schema: 1,
		Items: []capability.Capability{
			{ID: "off", Kind: capability.KindCLI, Enabled: false},
			{ID: "cli", Kind: capability.KindCLI, Enabled: true},
			{ID: "mcp", Kind: capability.KindMCP, Enabled: true},
		},
	}

	got, ok := set.ByID("off")
	if !ok || got.ID != "off" || got.Enabled {
		t.Fatalf("ByID(off) = (%+v, %v), want disabled item", got, ok)
	}
	if _, ok := set.ByID("missing"); ok {
		t.Fatal("ByID(missing) = true, want false")
	}

	matched := set.For(route.AgentClaude, route.RunnerCLI)
	if len(matched) != 2 || matched[0].ID != "cli" || matched[1].ID != "mcp" {
		t.Fatalf("For(claude, cli) = %+v, want [cli mcp]", matched)
	}
	matched[0].ID = "mutated"
	if set.Items[1].ID != "cli" {
		t.Fatal("For result aliased Set.Items")
	}
}
