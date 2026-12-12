package cli

import (
	"context"
	"path/filepath"

	"github.com/edotau/claude-code/internal/agents"
	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/mcp"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// mountWorkflowMCPTools lazily mounts MCP servers declared by doc or matched roster entries.
func mountWorkflowMCPTools(
	ctx context.Context, doc *skilldoc.Doc, workdir string,
	roster subagents.Roster, defaultAgentType string, base capability.ToolInvoker,
) (capability.ToolInvoker, func()) {
	requested := agents.RequestedMCPServersWithRoster(doc, roster, defaultAgentType)
	if len(requested) == 0 {
		return base, func() {}
	}
	cfgs := resolveWorkflowMCPConfigs(ctx, requested, workdir)
	if len(cfgs) == 0 {
		return base, func() {}
	}
	return agents.MountMCPServers(ctx, cfgs, base, mcp.Connect)
}

func resolveWorkflowMCPConfigs(ctx context.Context, requested []string, workdir string) []mcp.ServerConfig {
	byID := map[string]mcp.ServerConfig{}
	if set, err := gateway.LoadCapabilities(ctx); err == nil {
		for _, item := range set.Items {
			if item.Kind == capability.KindMCP && item.Enabled {
				byID[item.ID] = mcp.FromCapability(item)
			}
		}
	}
	agents.LoadMCPJSONServers(filepath.Join(paths.ConfigDir(), ".mcp.json"), byID)
	if root, err := paths.RepoRoot(workdir); err == nil && root != "" {
		agents.LoadMCPJSONServers(filepath.Join(root, ".mcp.json"), byID)
	}
	var out []mcp.ServerConfig
	for _, id := range requested {
		if cfg, ok := byID[id]; ok && cfg.Validate() == nil {
			out = append(out, cfg)
		}
	}
	return out
}
