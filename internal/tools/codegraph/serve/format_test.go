package serve_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/tools/codegraph/serve"
)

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
