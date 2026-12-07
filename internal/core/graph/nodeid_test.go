package graph_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/graph"
)

func TestNodeIDParsing(t *testing.T) {
	cases := []struct {
		id     graph.NodeID
		prefix string
		value  string
		kind   graph.NodeKind
		valid  bool
	}{
		{"mod:github.com/example/app", "mod", "github.com/example/app", graph.NodeModule, true},
		{"pkg:internal/core/graph", "pkg", "internal/core/graph", graph.NodePackage, true},
		{"ext:golang.org/x/sync", "ext", "golang.org/x/sync", graph.NodePackage, true},
		{"file:a/b.go", "file", "a/b.go", graph.NodeFile, true},
		{"sym:pkg.Type:Method", "sym", "pkg.Type:Method", graph.NodeSymbol, true},
		{"pkg:", "pkg", "", graph.NodePackage, false},
		{"unknown:foo", "unknown", "foo", "", false},
		{"bare", "", "bare", "", false},
		{"", "", "", "", false},
	}
	for _, tc := range cases {
		if tc.id.Prefix() != tc.prefix || tc.id.Value() != tc.value || tc.id.Kind() != tc.kind || tc.id.IsValid() != tc.valid {
			t.Errorf("NodeID(%q) = (prefix=%q value=%q kind=%q valid=%v)",
				tc.id, tc.id.Prefix(), tc.id.Value(), tc.id.Kind(), tc.id.IsValid())
		}
	}
}
