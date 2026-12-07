package serve_test

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/tools/codegraph/serve"
)

type stubQuerier struct {
	got graph.Query
	res graph.Result
}

func (s *stubQuerier) Query(_ context.Context, q graph.Query) (graph.Result, error) {
	s.got = q
	return s.res, nil
}

func TestCapabilitiesAndToolNames(t *testing.T) {
	caps := serve.Capabilities()
	if len(caps) != 2 || caps[0].ID != serve.CapabilityCLI || caps[1].ID != serve.CapabilityMCP {
		t.Fatalf("Capabilities = %+v", caps)
	}
	names := serve.ToolNames()
	mcpCap := serve.MCPCapability()
	if len(mcpCap.MCP.Tools) != len(names) {
		t.Fatalf("MCP tool count = %d, want %d", len(mcpCap.MCP.Tools), len(names))
	}
	for i, tool := range mcpCap.MCP.Tools {
		if tool.Name != names[i] || tool.Access != "read" || !tool.Idempotent {
			t.Errorf("tool[%d] = %+v, want read/idempotent %q", i, tool, names[i])
		}
	}
}

func TestFormat(t *testing.T) {
	impact := serve.Format(graph.Result{
		Op:       graph.OpImpact,
		Snapshot: graph.Snapshot{Files: 2, Packages: 1, Symbols: 3, Edges: 4, StalePackages: 1},
		Hits: []graph.Hit{
			{Depth: 2, Via: graph.EdgeCalls, Tier: graph.TierExact, Node: graph.Node{ID: "sym:b.Two"}},
			{Depth: 1, Via: graph.EdgeCalls, Tier: graph.TierExact, Node: graph.Node{ID: "sym:a.One"}},
		},
		More:       3,
		Unresolved: []string{"missing"},
	})
	if strings.Index(impact, "d1 ") > strings.Index(impact, "d2 ") {
		t.Errorf("impact hits not sorted by depth:\n%s", impact)
	}
	for _, want := range []string{"1 stale packages", "more: 3", "unresolved: missing"} {
		if !strings.Contains(impact, want) {
			t.Errorf("impact output missing %q:\n%s", want, impact)
		}
	}
	nodes := make([]graph.Node, serve.MaxTextRows+5)
	for i := range nodes {
		nodes[i] = graph.Node{ID: graph.NodeID(fmt.Sprintf("sym:p.F%d", i)), Kind: graph.NodeSymbol, SymKind: graph.SymFunc}
	}
	if out := serve.Format(graph.Result{Op: graph.OpSymbol, Nodes: nodes}); !strings.Contains(out, "... 5 more rows") {
		t.Errorf("expected truncation footer in:\n%s", out)
	}
	if out := serve.Format(graph.Result{Op: graph.OpCycles}); !strings.Contains(out, "no cycles") {
		t.Errorf("expected empty cycles note in:\n%s", out)
	}
}

func TestServerAndRunStdio(t *testing.T) {
	ctx := context.Background()
	stub := &stubQuerier{res: graph.Result{
		Op:    graph.OpSymbol,
		Nodes: []graph.Node{{ID: "sym:pkg.Foo", Kind: graph.NodeSymbol, SymKind: graph.SymFunc, File: "pkg/a.go", Line: 10}},
	}}
	st, ct := mcp.NewInMemoryTransports()
	ss, err := serve.NewServer("/fixed/root", stub).Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = ss.Close() }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = cs.Close() }()
	listed, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	gotNames := make([]string, 0, len(listed.Tools))
	for _, tool := range listed.Tools {
		gotNames = append(gotNames, tool.Name)
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint || !tool.Annotations.IdempotentHint {
			t.Errorf("tool %q annotations = %+v, want read-only and idempotent", tool.Name, tool.Annotations)
		}
	}
	wantNames := slices.Clone(serve.ToolNames())
	slices.Sort(gotNames)
	slices.Sort(wantNames)
	if !slices.Equal(gotNames, wantNames) {
		t.Fatalf("listed tools = %v, want %v", gotNames, wantNames)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: serve.ToolSymbol, Arguments: map[string]any{"names": []string{"Foo"}}})
	if err != nil || res.IsError || len(res.Content) == 0 {
		t.Fatalf("CallTool = (%+v, %v)", res, err)
	}
	if stub.got.Root != "/fixed/root" || !stub.got.ReadOnlySync || stub.got.Op != graph.OpSymbol {
		t.Fatalf("unexpected query bound by server: %+v", stub.got)
	}
	if err := serve.RunStdio(ctx, "/fixed/root", stub, strings.NewReader(""), &bytes.Buffer{}); err != nil {
		t.Fatalf("RunStdio EOF: %v", err)
	}
}
