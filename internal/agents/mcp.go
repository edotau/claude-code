package agents

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/mcp"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
	"github.com/edotau/claude-code/internal/tools/toolset"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

func RequestedMCPServers(doc *skilldoc.Doc) []string {
	return RequestedMCPServersWithRoster(doc, nil, "")
}

// RequestedMCPServersWithRoster collects mcp:* capabilities from doc stages and matched roster entries.
func RequestedMCPServersWithRoster(doc *skilldoc.Doc, roster subagents.Roster, defaultAgentType string) []string {
	if doc == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	addList := func(uses []string) {
		for _, u := range uses {
			id := strings.TrimSpace(u)
			if strings.HasPrefix(id, "mcp:") && len(id) > len("mcp:") && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	addAgent := func(agentType string) {
		if len(roster) == 0 || strings.TrimSpace(agentType) == "" {
			return
		}
		if entry, ok := roster.Lookup(strings.TrimSpace(agentType)); ok {
			addList(entry.Uses)
		}
	}
	addList(doc.Front.Uses)
	addAgent(defaultAgentType)
	var walkStages func([]skilldoc.Stage)
	walkStages = func(stages []skilldoc.Stage) {
		for _, st := range stages {
			addList(st.Uses)
			if st.Kind == skilldoc.StageAgent || st.Kind == skilldoc.StageFanOut {
				addAgent(cmp.Or(st.AgentType, defaultAgentType, string(st.Route.Agent), string(doc.Front.Route.Agent)))
			}
			if len(st.Steps) > 0 {
				walkStages(st.Steps)
			}
		}
	}
	walkStages(doc.Stages)
	return out
}

func LoadMCPJSONServers(file string, dst map[string]mcp.ServerConfig) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return
	}
	cfg, _, err := vendorcfg.NewClaude().Decode(raw)
	if err != nil {
		return
	}
	for _, srv := range cfg.MCPServers {
		name := strings.TrimSpace(srv.Name)
		if name == "" {
			continue
		}
		id := "mcp:" + name
		dst[id] = mcp.ServerConfig{
			Name:      id,
			Transport: srv.Transport,
			Command:   srv.Command,
			Args:      srv.Args,
			URL:       srv.URL,
			Env:       srv.Env,
		}
	}
}

// connectMCPServers connects every named server at once; one that fails or has no tools is left out.
func connectMCPServers(ctx context.Context, mgr *mcp.Manager, names []string) []*mcp.Server {
	one := func(name string) *mcp.Server {
		s, err := mgr.Server(ctx, name)
		if err != nil || len(s.Tools) == 0 {
			return nil
		}
		return s
	}
	if len(names) == 1 {
		return []*mcp.Server{one(names[0])}
	}
	servers, _ := parallel.Map(context.WithoutCancel(ctx), len(names), names,
		func(_ context.Context, name string) (*mcp.Server, error) { return one(name), nil })
	return servers
}

func MountMCPServers(
	ctx context.Context, cfgs []mcp.ServerConfig, base capability.ToolInvoker, connect mcp.ConnectFunc,
) (capability.ToolInvoker, func()) {
	byName := make(map[string]mcp.ServerConfig, len(cfgs))
	names := make([]string, 0, len(cfgs))
	for _, cfg := range cfgs {
		if _, dup := byName[cfg.Name]; !dup {
			names = append(names, cfg.Name)
		}
		byName[cfg.Name] = cfg
	}
	mgr := mcp.NewManager(byName, connect, mcp.ManagerConfig{})
	closeAll := func() { _ = mgr.Close() }
	mcpReg := toolset.NewRegistry(
		toolset.WithTimeout(SharedToolTimeout),
		toolset.WithMaxConcurrentTools(SharedToolMaxConc),
	)
	mounted := 0
	for _, s := range connectMCPServers(ctx, mgr, names) {
		if s == nil {
			continue
		}
		for _, tool := range s.Tools {
			_ = mcpReg.Register(tool)
		}
		mounted++
	}
	if mounted == 0 {
		return base, closeAll
	}
	return chainedToolInvoker{primary: mcpReg, fallback: base}, closeAll
}

type chainedToolInvoker struct {
	primary  *toolset.Registry
	fallback capability.ToolInvoker
}

func (c chainedToolInvoker) CallTool(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
	if c.primary != nil {
		if _, ok := c.primary.Spec(name); ok {
			return c.primary.CallTool(ctx, name, args)
		}
	}
	if c.fallback != nil {
		return c.fallback.CallTool(ctx, name, args)
	}
	return nil, &capability.ToolError{Code: capability.ErrNotFound, Tool: name, Message: "tool not found"}
}

// Limits every workflow tool call shares: how long one call may take and how many run at once.
const (
	SharedToolTimeout = 30 * time.Second
	SharedToolMaxConc = 8
)

// MountWorkflowMCP lazily mounts MCP servers declared by doc or matched roster entries.
func MountWorkflowMCP(
	ctx context.Context, doc *skilldoc.Doc, workdir string,
	roster subagents.Roster, defaultAgentType string, base capability.ToolInvoker,
) (capability.ToolInvoker, func()) {
	requested := RequestedMCPServersWithRoster(doc, roster, defaultAgentType)
	if len(requested) == 0 {
		return base, func() {}
	}
	cfgs := resolveWorkflowMCPConfigs(ctx, requested, workdir)
	if len(cfgs) == 0 {
		return base, func() {}
	}
	return MountMCPServers(ctx, cfgs, base, mcp.Connect)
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
	LoadMCPJSONServers(filepath.Join(paths.ConfigDir(), ".mcp.json"), byID)
	if root, err := paths.RepoRoot(workdir); err == nil && root != "" {
		LoadMCPJSONServers(filepath.Join(root, ".mcp.json"), byID)
	}
	var out []mcp.ServerConfig
	for _, id := range requested {
		if cfg, ok := byID[id]; ok && cfg.Validate() == nil {
			out = append(out, cfg)
		}
	}
	return out
}
