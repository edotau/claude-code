package workflow

import (
	"context"
	"os"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/tools/mcp"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
	"github.com/edotau/claude-code/internal/tools/toolset"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

type mcpConnectFunc func(context.Context, mcp.ServerConfig) (*sdkmcp.ClientSession, error)

func RequestedMCPServers(doc *skilldoc.Doc) []string {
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

func MountMCPServers(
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
		toolset.WithTimeout(SharedToolTimeout),
		toolset.WithMaxConcurrentTools(SharedToolMaxConc),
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

// Limits every workflow tool call shares: how long one call may take and how many run at once.
const (
	SharedToolTimeout = 30 * time.Second
	SharedToolMaxConc = 8
)
