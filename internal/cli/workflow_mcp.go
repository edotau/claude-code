package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/mcp"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
	"github.com/edotau/claude-code/internal/tools/toolset"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

type mcpConnectFunc func(context.Context, mcp.ServerConfig) (*sdkmcp.ClientSession, error)

// mountWorkflowMCPTools lazily mounts MCP servers only when doc declares uses: [mcp:...].
func mountWorkflowMCPTools(
	ctx context.Context, doc *skilldoc.Doc, workdir string, base capability.ToolInvoker,
) (capability.ToolInvoker, func()) {
	requested := collectRequestedMCPServers(doc)
	if len(requested) == 0 {
		return base, func() {}
	}
	cfgs := resolveWorkflowMCPConfigs(ctx, requested, workdir)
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

func resolveWorkflowMCPConfigs(ctx context.Context, requested []string, workdir string) []mcp.ServerConfig {
	byID := map[string]mcp.ServerConfig{}
	if set, err := loadCapabilities(ctx); err == nil {
		for _, item := range set.Items {
			if item.Kind == capability.KindMCP && item.Enabled {
				byID[item.ID] = mcp.FromCapability(item)
			}
		}
	}
	loadMCPJSONServers(filepath.Join(paths.ConfigDir(), ".mcp.json"), byID)
	if root, err := paths.RepoRoot(workdir); err == nil && root != "" {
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

func loadMCPJSONServers(file string, dst map[string]mcp.ServerConfig) {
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

type mountedMCPServer struct {
	session *sdkmcp.ClientSession
	tools   []capability.FunctionTool
}

func connectAndDiscoverMCP(ctx context.Context, cfg mcp.ServerConfig, connect mcpConnectFunc) mountedMCPServer {
	if ctx.Err() != nil {
		return mountedMCPServer{}
	}
	connCtx, cancel := context.WithTimeout(ctx, cfg.EffectiveTimeout())
	sess, err := connect(connCtx, cfg)
	cancel()
	if err != nil || sess == nil {
		return mountedMCPServer{}
	}
	discCtx, discCancel := context.WithTimeout(ctx, cfg.EffectiveTimeout())
	tools, err := mcp.DiscoverTools(discCtx, sess)
	discCancel()
	if err != nil || len(tools) == 0 {
		_ = sess.Close()
		return mountedMCPServer{}
	}
	return mountedMCPServer{session: sess, tools: tools}
}

func mountMCPServers(
	ctx context.Context, cfgs []mcp.ServerConfig, base capability.ToolInvoker, connect mcpConnectFunc,
) (capability.ToolInvoker, func()) {
	var mounted []mountedMCPServer
	if len(cfgs) == 1 {
		mounted = []mountedMCPServer{connectAndDiscoverMCP(ctx, cfgs[0], connect)}
	} else {
		mounted, _ = parallel.Map(context.WithoutCancel(ctx), len(cfgs), cfgs,
			func(_ context.Context, cfg mcp.ServerConfig) (mountedMCPServer, error) {
				return connectAndDiscoverMCP(ctx, cfg, connect), nil
			})
	}
	mcpReg := toolset.NewRegistry(
		toolset.WithTimeout(sharedToolTimeout),
		toolset.WithMaxConcurrentTools(sharedToolMaxConc),
	)
	var sessions []*sdkmcp.ClientSession
	for _, m := range mounted {
		if m.session == nil {
			continue
		}
		for _, tool := range m.tools {
			_ = mcpReg.Register(tool)
		}
		sessions = append(sessions, m.session)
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

// capabilityEnv resolves the vault secrets the applicable capabilities declare for a CLI launch of agent;
// a vault that cannot be opened only matters when a capability declares a secret.
func capabilityEnv(ctx context.Context, agent route.AgentID, vaultPath string) ([]string, error) {
	store, err := openVaultStore(ctx, vaultPath)
	if err != nil {
		store = nil
	} else {
		defer func() { _ = store.Close() }()
	}
	var overlays toolset.OverlayReader
	var secrets launch.SecretReader
	if store != nil {
		overlays, secrets = store, store
	}
	set, err := toolset.LoadFromVault(toolset.DefaultCapabilities(), overlays)
	if err != nil {
		return nil, err
	}
	return launch.CapEnv(ctx, set, agent, route.RunnerCLI, secrets)
}

// loadCapabilities merges the built-ins with the vault overlay; a vault that will not open means no overlay.
func loadCapabilities(ctx context.Context) (capability.Set, error) {
	store, closeStore := optionalVault(ctx)
	defer closeStore()
	var overlays toolset.OverlayReader // a typed nil *vault.Store must not reach the interface
	if store != nil {
		overlays = store
	}
	return toolset.LoadFromVault(toolset.DefaultCapabilities(), overlays)
}

// declaredCapabilities is the set the doctor MCP check compares vendor files against; nil when it cannot load.
func declaredCapabilities() *capability.Set {
	set, err := loadCapabilities(context.Background())
	if err != nil {
		return nil
	}
	return &set
}
