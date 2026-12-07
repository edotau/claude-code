package serve_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/tools/codegraph/serve"
)

func TestCapabilitiesAndToolNames(t *testing.T) {
	caps := serve.Capabilities()
	if len(caps) != 2 || caps[0].ID != serve.CapabilityCLI || caps[1].ID != serve.CapabilityMCP {
		t.Fatalf("Capabilities = %+v", caps)
	}
	names := serve.ToolNames()
	mcpCap := serve.MCPCapability()
	if len(mcpCap.MCP.Tools) != len(names) {
		t.Fatalf("MCP tool count = %d, want %d", len(mcpCap.MCP.Tools), len(names))
	}
	for i, tool := range mcpCap.MCP.Tools {
		if tool.Name != names[i] || tool.Access != "read" || !tool.Idempotent {
			t.Errorf("tool[%d] = %+v, want read/idempotent %q", i, tool, names[i])
		}
	}
}
