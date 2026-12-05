package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/mcp"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
	"github.com/edotau/claude-code/internal/tools/toolset"
)

type mcpConnectFunc func(context.Context, mcp.ServerConfig) (*sdkmcp.ClientSession, error)

// mountWorkflowMCPTools lazily mounts MCP servers only when doc declares uses: [mcp:...].
func mountWorkflowMCPTools(
	ctx context.Context, doc *skilldoc.Doc, base capability.ToolInvoker,
) (capability.ToolInvoker, func()) {
	requested := collectRequestedMCPServers(doc)
	if len(requested) == 0 {
		return base, func() {}
	}
	cfgs := resolveWorkflowMCPConfigs(requested)
	if len(cfgs) == 0 {
		return base, func() {}
	}
	return mountMCPServers(ctx, cfgs, base, mcp.Connect)
}

func collectRequestedMCPServers(doc *skilldoc.Doc) []string {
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
	addList(doc.Front.Uses)
	var walkStages func([]skilldoc.Stage)
	walkStages = func(stages []skilldoc.Stage) {
		for _, st := range stages {
			addList(st.Uses)
			if len(st.Steps) > 0 {
				walkStages(st.Steps)
			}
		}
	}
	walkStages(doc.Stages)
	return out
}

func resolveWorkflowMCPConfigs(requested []string) []mcp.ServerConfig {
	byID := map[string]mcp.ServerConfig{}
	var overlay []byte
	if raw, err := os.ReadFile(filepath.Join(paths.ConfigDir(), "capabilities.json")); err == nil {
		overlay = raw
	}
	if set, err := toolset.Load(toolset.DefaultCapabilities(), overlay); err == nil {
		for _, item := range set.Items {
			if item.Kind == capability.KindMCP && item.Enabled {
				byID[item.ID] = mcp.FromCapability(item)
			}
		}
	}
	loadMCPJSONServers(filepath.Join(paths.ConfigDir(), ".mcp.json"), byID)
	if root, err := paths.RepoRoot(""); err == nil && root != "" {
		loadMCPJSONServers(filepath.Join(root, ".mcp.json"), byID)
	}
	var out []mcp.ServerConfig
	for _, id := range requested {
		if cfg, ok := byID[id]; ok && cfg.Validate() == nil {
			out = append(out, cfg)
		}
	}
	return out
}

type mcpJSONDoc struct {
	MCPServers map[string]struct {
		Type    string            `json:"type"`
		Command string            `json:"command"`
		Args    []string          `json:"args"`
		URL     string            `json:"url"`
		Env     map[string]string `json:"env"`
	} `json:"mcpServers"`
}

func loadMCPJSONServers(file string, dst map[string]mcp.ServerConfig) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return
	}
	var doc mcpJSONDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return
	}
	for name, srv := range doc.MCPServers {
		id := "mcp:" + strings.TrimSpace(name)
		dst[id] = mcp.ServerConfig{
			Name:      id,
			Transport: srv.Type,
			Command:   srv.Command,
			Args:      srv.Args,
			URL:       srv.URL,
			Env:       srv.Env,
		}
	}
}

func mountMCPServers(
	ctx context.Context, cfgs []mcp.ServerConfig, base capability.ToolInvoker, connect mcpConnectFunc,
) (capability.ToolInvoker, func()) {
	mcpReg := toolset.NewRegistry(
		toolset.WithTimeout(sharedToolTimeout),
		toolset.WithMaxConcurrentTools(sharedToolMaxConc),
	)
	var sessions []*sdkmcp.ClientSession
	for _, cfg := range cfgs {
		connCtx, cancel := context.WithTimeout(ctx, cfg.EffectiveTimeout())
		sess, err := connect(connCtx, cfg)
		cancel()
		if err != nil || sess == nil {
			continue
		}
		discCtx, discCancel := context.WithTimeout(ctx, cfg.EffectiveTimeout())
		tools, err := mcp.DiscoverTools(discCtx, sess)
		discCancel()
		if err != nil {
			_ = sess.Close()
			continue
		}
		for _, tool := range tools {
			_ = mcpReg.Register(tool)
		}
		sessions = append(sessions, sess)
	}
	closeAll := func() {
		for _, s := range sessions {
			_ = s.Close()
		}
	}
	if len(sessions) == 0 {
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
