package cli

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/edotau/claude-code/internal/agents"
	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/tools/mcp"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestWorkflowLazyMCPMounting(t *testing.T) {
	noMCP := &skilldoc.Doc{Name: "plain", Front: skilldoc.Frontmatter{Uses: []string{"cli:graph"}}}
	if got := agents.RequestedMCPServers(noMCP); len(got) != 0 {
		t.Fatalf("collectRequestedMCPServers(noMCP) = %v, want empty", got)
	}
	base := sharedToolRegistry()
	inv, closeNoop := mountWorkflowMCPTools(t.Context(), noMCP, "", nil, "", base)
	closeNoop()
	if inv != base {
		t.Fatal("mountWorkflowMCPTools wrapped base when no mcp:* was requested")
	}
	// Verify repo .mcp.json resolution uses workdir (not process cwd) via vendorcfg.NewClaude().
	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".mcp.json"),
		[]byte(`{"mcpServers":{"repo_srv":{"command":"echo","args":["ok"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfgs := resolveWorkflowMCPConfigs(context.Background(), []string{"mcp:repo_srv"}, repoDir); len(cfgs) != 1 || cfgs[0].Command != "echo" {
		t.Fatalf("resolveWorkflowMCPConfigs(workdir) = %+v, want repo_srv", cfgs)
	}
	withMCP := &skilldoc.Doc{
		Name:  "mcp-wf",
		Front: skilldoc.Frontmatter{Uses: []string{"mcp:graph", "cli:rg"}},
		Stages: []skilldoc.Stage{{
			Key: "fan", Uses: []string{"mcp:graph"},
			Steps: []skilldoc.Stage{{Key: "sub", Uses: []string{"mcp:custom"}}},
		}},
	}
	want := []string{"mcp:graph", "mcp:custom"}
	if got := agents.RequestedMCPServers(withMCP); !reflect.DeepEqual(got, want) {
		t.Fatalf("collectRequestedMCPServers = %v, want %v", got, want)
	}
	roster := subagents.Roster{{Name: "claude", Uses: []string{"cli:graph", "mcp:codemode"}}}
	agentDoc := &skilldoc.Doc{Name: "ag", Stages: []skilldoc.Stage{{Key: "s1", Kind: skilldoc.StageAgent, AgentType: "claude"}}}
	if got := agents.RequestedMCPServersWithRoster(agentDoc, roster, ""); !reflect.DeepEqual(got, []string{"mcp:codemode"}) {
		t.Fatalf("RequestedMCPServersWithRoster = %v, want [mcp:codemode]", got)
	}
	verifyInMemoryMCPMount(t, base)
}

func verifyInMemoryMCPMount(t *testing.T, base capability.ToolInvoker) {
	t.Helper()
	type echoIn struct {
		Msg string `json:"msg"`
	}
	srv := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "test-mcp", Version: "1.0.0"}, nil)
	sdkmcp.AddTool(srv, &sdkmcp.Tool{Name: "ping_echo", Description: "echo message"},
		func(_ context.Context, _ *sdkmcp.CallToolRequest, in echoIn) (*sdkmcp.CallToolResult, map[string]any, error) {
			return nil, map[string]any{"echo": in.Msg}, nil
		})
	st, ct := sdkmcp.NewInMemoryTransports()
	srvSess, err := srv.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srvSess.Close() }()
	connect := func(ctx context.Context, _ mcp.ServerConfig) (*sdkmcp.ClientSession, error) {
		return sdkmcp.NewClient(&sdkmcp.Implementation{Name: "cli", Version: "1.0.0"}, nil).Connect(ctx, ct, nil)
	}
	inv, closeMCP := agents.MountMCPServers(t.Context(), []mcp.ServerConfig{{Name: "mcp:test"}}, base, connect)
	defer closeMCP()
	out, err := inv.CallTool(t.Context(), "ping_echo", map[string]any{"msg": "hi"})
	if err != nil || out["echo"] != "hi" {
		t.Fatalf("mounted MCP CallTool = (%v, %v)", out, err)
	}
}
