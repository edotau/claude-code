package capability_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/route"
)

var benchCatalog = capability.Set{
	Schema: 1,
	Items: []capability.Capability{
		{ID: "cli:graph", Kind: capability.KindCLI, Enabled: true},
		{ID: "mcp:graph", Kind: capability.KindMCP, Enabled: true},
		{ID: "mcp:codemode", Kind: capability.KindMCP, Enabled: true},
		{ID: "builtin:read", Kind: capability.KindBuiltin, Enabled: true},
		{ID: "cli:rclone", Kind: capability.KindCLI, Enabled: true},
		{ID: "mcp:web_search", Kind: capability.KindMCP},
		{ID: "mcp:browser", Kind: capability.KindMCP},
	},
}

func BenchmarkSetByID(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		benchCatalog.ByID("mcp:codemode")
		benchCatalog.ByID("mcp:missing")
	}
}

func BenchmarkSetFor(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		benchCatalog.For(route.AgentClaude, route.RunnerCLI)
	}
}
