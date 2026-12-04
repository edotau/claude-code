package toolset

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/route"
)

// TestLoadMergesOverlayAndClonesDefaults checks defaults loading, defensive cloning, and overlay operations.
func TestLoadMergesOverlayAndClonesDefaults(t *testing.T) {
	if set, err := Load(DefaultCapabilities(), nil); err != nil || set.Schema != Schema || len(set.Items) == 0 {
		t.Fatalf("Load(DefaultCapabilities, nil) = (%+v, %v)", set, err)
	}
	defaults := []capability.Capability{
		{ID: "cli:a", Kind: capability.KindCLI, Access: capability.AccessRead, Enabled: true},
		{ID: "mcp:b", Kind: capability.KindMCP, Args: []string{"orig"}, Transport: capability.TransportStdio, Access: capability.AccessNetwork},
		{ID: "cli:drop", Kind: capability.KindCLI, Access: capability.AccessRead, Enabled: true},
	}
	overlay := []byte(`{
		"schema": 1,
		"capabilities": {
			"cli:a": {"kind": "cli", "command": "tool-a", "access": "read"},
			"mcp:b": {"enabled": true},
			"cli:drop": null
		},
		"items": [
			{"id": "cli:added", "kind": "cli", "access": "exec"}
		]
	}`)
	set, err := Load(defaults, overlay)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	defaults[1].Args[0] = "mutated"

	gotIDs := make([]string, len(set.Items))
	for i, item := range set.Items {
		gotIDs[i] = item.ID
	}
	if !slices.Equal(gotIDs, []string{"cli:a", "mcp:b", "cli:added"}) {
		t.Fatalf("item order = %v, want [cli:a mcp:b cli:added]", gotIDs)
	}
	if row, _ := set.ByID("cli:a"); row.Command != "tool-a" || !row.Enabled {
		t.Fatalf("replaced cli:a = %+v", row)
	}
	if row, _ := set.ByID("mcp:b"); !row.Enabled || !slices.Equal(row.Args, []string{"orig"}) {
		t.Fatalf("toggled mcp:b = %+v", row)
	}
}

// TestLoadRejectsInvalidInputs verifies strict schema, field, duplicate, and enum validation.
func TestLoadRejectsInvalidInputs(t *testing.T) {
	base := []capability.Capability{
		{ID: "cli:a", Kind: capability.KindCLI, Access: capability.AccessRead, Enabled: true},
	}
	badOverlays := []struct {
		name string
		json string
	}{
		{"wrong schema", `{"schema": 9}`},
		{"unknown top field", `{"unknown": true}`},
		{"trailing data", `{}{}`},
		{"toggle missing id", `{"capabilities": {"cli:missing": {"enabled": true}}}`},
		{"partial row without kind", `{"capabilities": {"cli:a": {"enabled": true, "summary": "x"}}}`},
		{"duplicate id across forms", `{"capabilities": {"cli:a": null}, "items": [{"id": "cli:a", "enabled": false}]}`},
		{"mismatched key and id", `{"capabilities": {"cli:a": {"id": "cli:b", "kind": "cli", "access": "read"}}}`},
		{"invalid kind", `{"capabilities": {"cli:a": {"kind": "bogus", "access": "read"}}}`},
	}
	for _, tc := range badOverlays {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Load(base, []byte(tc.json)); err == nil {
				t.Fatalf("Load(%s) succeeded, want error", tc.name)
			}
		})
	}
	if _, err := Load([]capability.Capability{base[0], base[0]}, nil); err == nil {
		t.Fatal("Load accepted duplicate default ids")
	}
}

// TestFilterByAgentAndRunner verifies Filter applies enabled, agent, and runner constraints in order.
func TestFilterByAgentAndRunner(t *testing.T) {
	set, err := Load([]capability.Capability{
		{ID: "cli:claude", Kind: capability.KindCLI, Agents: []route.AgentID{route.AgentClaude}, Access: capability.AccessRead, Enabled: true},
		{ID: "mcp:all", Kind: capability.KindMCP, Access: capability.AccessRead, Enabled: true},
		{ID: "cli:off", Kind: capability.KindCLI, Access: capability.AccessRead, Enabled: false},
	}, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := Filter(set, route.AgentClaude, route.RunnerCLI); len(got) != 2 || got[0].ID != "cli:claude" || got[1].ID != "mcp:all" {
		t.Fatalf("Filter(claude, cli) = %+v", got)
	}
	if got := Filter(set, route.AgentGemini, route.RunnerCLI); len(got) != 1 || got[0].ID != "mcp:all" {
		t.Fatalf("Filter(gemini, cli) = %+v", got)
	}
	if got := Filter(set, route.AgentClaude, route.RunnerPi); len(got) != 1 || got[0].ID != "cli:claude" {
		t.Fatalf("Filter(claude, pi) = %+v", got)
	}
}

func TestRegistryCallRetryAndErrors(t *testing.T) {
	attempts := 0
	tool := NewFuncTool(
		capability.ToolSpec{Name: "demo.echo", Description: "echo", Access: capability.AccessRead, Idempotent: true},
		func(_ context.Context, in struct {
			Query string `json:"query"`
		}) (map[string]any, error) {
			attempts++
			if attempts == 1 {
				return nil, &capability.ToolError{Code: capability.ErrRateLimit, Message: "slow down", Suggestion: "retry"}
			}
			return map[string]any{"echo": in.Query}, nil
		},
	)
	reg := NewRegistry(WithTimeout(time.Second), WithMiddleware(WithRetry(2, time.Millisecond)))
	if err := reg.Register(tool); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := reg.Register(tool); ErrorCodeOf(err) != capability.ErrInvalidArgs {
		t.Fatalf("duplicate Register err = %v, want ErrInvalidArgs", err)
	}
	out, err := reg.CallTool(context.Background(), "demo.echo", map[string]any{"query": "hi"})
	if err != nil || out["echo"] != "hi" || attempts != 2 {
		t.Fatalf("CallTool = (%v, %v) attempts=%d", out, err, attempts)
	}
	if _, err := reg.CallTool(context.Background(), "missing", nil); ErrorCodeOf(err) != capability.ErrNotFound || !IsFatal(err) {
		t.Fatalf("missing tool err = %v, want fatal ErrNotFound", err)
	}
	if got := reg.Names(); !slices.Equal(got, []string{"demo.echo"}) {
		t.Fatalf("Names = %v", got)
	}
}

func TestRegistryLazyLoader(t *testing.T) {
	reg := NewRegistry()
	loads := 0
	if err := reg.RegisterLazy(capability.ToolSpec{Name: "demo.lazy", Access: capability.AccessRead}, func() (capability.FunctionTool, error) {
		loads++
		return NewFuncTool(capability.ToolSpec{Name: "demo.lazy", Access: capability.AccessRead},
			func(_ context.Context, _ struct{}) (map[string]any, error) { return map[string]any{"ok": true}, nil }), nil
	}); err != nil {
		t.Fatalf("RegisterLazy: %v", err)
	}
	if len(reg.List()) != 1 || loads != 0 {
		t.Fatalf("List triggered lazy loader: len=%d loads=%d", len(reg.List()), loads)
	}
	for range 2 {
		if out, err := reg.CallTool(context.Background(), "demo.lazy", nil); err != nil || out["ok"] != true {
			t.Fatalf("CallTool(demo.lazy) = (%v, %v)", out, err)
		}
	}
	if loads != 1 {
		t.Fatalf("lazy loads = %d, want 1", loads)
	}
}
