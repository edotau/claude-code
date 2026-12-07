package serve_test

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/tools/codegraph/serve"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type stubQuerier struct {
	got graph.Query
	res graph.Result
}

func (s *stubQuerier) Query(_ context.Context, q graph.Query) (graph.Result, error) {
	s.got = q
	return s.res, nil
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
