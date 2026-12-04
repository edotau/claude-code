package serve

// CapabilitySpec is a plain capability row shaped like the access plan's Capability (T38) and invocation blocks (T40).
type CapabilitySpec struct {
	ID     string         `json:"id"`
	Kind   string         `json:"kind"`
	Title  string         `json:"title,omitempty"`
	Access string         `json:"access"`
	CLI    *CLIInvocation `json:"cli,omitempty"`
	MCP    *MCPInvocation `json:"mcp,omitempty"`
}

// CLIInvocation is the `cli` block: a command on PATH and an argv that exits 0 when it is installed.
type CLIInvocation struct {
	Command string   `json:"command"`
	Args    []string `json:"args,omitempty"`
	Check   []string `json:"check,omitempty"`
}

// MCPInvocation is the `mcp` block for a stdio server the harness itself provides.
type MCPInvocation struct {
	Transport string     `json:"transport"`
	Command   string     `json:"command"`
	Args      []string   `json:"args,omitempty"`
	Tools     []ToolSpec `json:"tools,omitempty"`
}

// ToolSpec is one MCP tool's access; it renders to readOnlyHint/idempotentHint, which NewServer already sets.
type ToolSpec struct {
	Name       string `json:"name"`
	Access     string `json:"access"`
	Idempotent bool   `json:"idempotent,omitempty"`
}

// Capability ids for the two graph surfaces.
const (
	CapabilityCLI = "cli:graph"
	CapabilityMCP = "mcp:graph"
)

// Capabilities returns the cli:graph and mcp:graph rows; access is read because the only write is the tool's index.
func Capabilities() []CapabilitySpec {
	return []CapabilitySpec{CLICapability(), MCPCapability()}
}

// CLICapability is the shell surface; it reaches every runner, pi included, since pi runs without MCP.
func CLICapability() CapabilitySpec {
	return CapabilitySpec{
		ID:     CapabilityCLI,
		Kind:   "cli",
		Title:  "Code graph queries: claude-code graph <verb>",
		Access: "read",
		CLI: &CLIInvocation{
			Command: "claude-code",
			Args:    []string{"graph"},
			Check:   []string{"claude-code", "graph", "stats", "--sync", "skip"},
		},
	}
}

// MCPCapability is the typed-tool surface served by RunStdio; its tool list is ToolNames, each read and idempotent.
func MCPCapability() CapabilitySpec {
	names := ToolNames()
	tools := make([]ToolSpec, len(names))
	for i, n := range names {
		tools[i] = ToolSpec{Name: n, Access: "read", Idempotent: true}
	}
	return CapabilitySpec{
		ID:     CapabilityMCP,
		Kind:   "mcp",
		Title:  "Code graph queries as typed MCP tools",
		Access: "read",
		MCP: &MCPInvocation{
			Transport: "stdio",
			Command:   "claude-code",
			Args:      []string{"graph", "serve", "--mcp"},
			Tools:     tools,
		},
	}
}
