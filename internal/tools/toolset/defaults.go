// Package toolset builds the capability list: built-in defaults plus a JSON overlay that replaces rows by id.
package toolset

import (
	"slices"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/route"
)

// Schema is the capability document version this package reads and writes.
const Schema = 1

// harnessBinary is the command the graph capabilities run; the launcher resolves it on PATH.
const harnessBinary = "claude-code"

// DefaultCapabilities returns the built-in rows in a fixed order; each call returns fresh slices the caller may edit.
func DefaultCapabilities() []capability.Capability {
	return []capability.Capability{
		{
			ID:      "cli:graph",
			Kind:    capability.KindCLI,
			Summary: "code graph queries over the indexed repository (callers, impact, layers)",
			Command: harnessBinary,
			Args:    []string{"graph"},
			Check:   []string{harnessBinary, "graph", "stats", "--sync", "skip"},
			Access:  capability.AccessRead,
			Enabled: true,
		},
		{
			ID:        "mcp:graph",
			Kind:      capability.KindMCP,
			Summary:   "code graph queries served over MCP",
			Command:   harnessBinary,
			Args:      []string{"graph", "serve", "--mcp"},
			Transport: capability.TransportStdio,
			Tools:     graphTools(),
			Access:    capability.AccessRead,
			Enabled:   true,
		},
		{
			ID:        "mcp:codemode",
			Kind:      capability.KindMCP,
			Summary:   "multi-language script runner (bash, sh, python, javascript, go) and upstream MCP proxy",
			Command:   harnessBinary,
			Args:      []string{"agents", "codemode", "--mcp"},
			Transport: capability.TransportStdio,
			Tools:     codemodeTools(),
			Access:    capability.AccessWrite,
			Enabled:   true,
		},
		{
			ID:      "builtin:read",
			Kind:    capability.KindBuiltin,
			Summary: "the agent's own file read, list and search tools",
			Tools:   []capability.ToolSpec{{Name: "read", Access: capability.AccessRead, Idempotent: true}},
			Access:  capability.AccessRead,
			Enabled: true,
		},
		cliRcloneCapability(),
		placeholder("mcp:web_search", "web search; the overlay supplies the server command or URL"),
		placeholder("mcp:browser", "browser automation; the overlay supplies the server command or URL"),
	}
}

func cliRcloneCapability() capability.Capability {
	return capability.Capability{
		ID:      "cli:rclone",
		Kind:    capability.KindCLI,
		Summary: "Cloud and SFTP storage sync for encrypted memory archive offload",
		Command: "rclone",
		Check:   []string{"rclone", "version"},
		Access:  capability.AccessWrite,
		Enabled: true,
	}
}

// codemodeTools names the Meta-MCP codemode server's script execution and progressive discovery tools.
func codemodeTools() []capability.ToolSpec {
	return []capability.ToolSpec{
		{Name: "run_script", Access: capability.AccessWrite},
		{Name: "run_goroutines", Access: capability.AccessWrite},
		{Name: "list_tools", Access: capability.AccessRead, Idempotent: true},
		{Name: "search_tools", Access: capability.AccessRead, Idempotent: true},
		{Name: "describe_tool", Access: capability.AccessRead, Idempotent: true},
		{Name: "chatroom_send", Access: capability.AccessWrite},
		{Name: "chatroom_read", Access: capability.AccessRead},
		{Name: "chatroom_rooms", Access: capability.AccessRead, Idempotent: true},
		{Name: "graph_slice", Access: capability.AccessRead, Idempotent: true},
		{Name: "ctx_search", Access: capability.AccessRead},
		{Name: "ctx_execute", Access: capability.AccessWrite},
		{Name: "ctx_batch", Access: capability.AccessWrite},
	}
}

// graphTools names the read-only tools the graph MCP server exposes, in its registration order.
func graphTools() []capability.ToolSpec {
	names := []string{
		"graph_symbol", "graph_callers", "graph_callees", "graph_implementers", "graph_dependents", "graph_impact",
		"graph_cycles", "graph_check", "graph_view", "graph_split", "graph_chunks", "graph_slice",
	}
	tools := make([]capability.ToolSpec, 0, len(names))
	for _, name := range names {
		tools = append(tools, capability.ToolSpec{Name: name, Access: capability.AccessRead, Idempotent: true})
	}
	return tools
}

// placeholder declares a network MCP row that stays disabled until an overlay replaces it with a real server.
func placeholder(id, summary string) capability.Capability {
	return capability.Capability{
		ID:        id,
		Kind:      capability.KindMCP,
		Summary:   summary,
		Transport: capability.TransportStdio,
		Access:    capability.AccessNetwork,
		Enabled:   false,
	}
}

// Filter returns the enabled capabilities that apply to the agent and runner, in declaration order.
func Filter(set capability.Set, agent route.AgentID, runner route.Runner) []capability.Capability {
	return slices.Clip(set.For(agent, runner))
}
