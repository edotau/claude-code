package toolset

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/route"
)

// TestFilterByAgentAndRunner verifies Filter applies enabled, agent, and runner constraints in order.
func TestFilterByAgentAndRunner(t *testing.T) {
	set, err := Load([]capability.Capability{
		{ID: "cli:claude", Kind: capability.KindCLI, Agents: []route.AgentID{route.AgentClaude}, Access: capability.AccessRead, Enabled: true},
		{ID: "mcp:all", Kind: capability.KindMCP, Access: capability.AccessRead, Enabled: true},
		{ID: "cli:off", Kind: capability.KindCLI, Access: capability.AccessRead, Enabled: false},
	}, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := Filter(set, route.AgentClaude, route.RunnerCLI); len(got) != 2 || got[0].ID != "cli:claude" || got[1].ID != "mcp:all" {
		t.Fatalf("Filter(claude, cli) = %+v", got)
	}
	if got := Filter(set, route.AgentGemini, route.RunnerCLI); len(got) != 1 || got[0].ID != "mcp:all" {
		t.Fatalf("Filter(gemini, cli) = %+v", got)
	}
	if got := Filter(set, route.AgentClaude, route.RunnerPi); len(got) != 1 || got[0].ID != "cli:claude" {
		t.Fatalf("Filter(claude, pi) = %+v", got)
	}
}
