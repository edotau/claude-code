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

func TestTierOrdering(t *testing.T) {
	ordered := []graph.Tier{graph.Tier("unknown"), graph.TierAmbiguous, graph.TierInferred, graph.TierExtracted, graph.TierExact}
	for i := 1; i < len(ordered); i++ {
		lo, hi := ordered[i-1], ordered[i]
		if hi.Rank() <= lo.Rank() {
			t.Fatalf("Rank(%q)=%d should exceed Rank(%q)=%d", hi, hi.Rank(), lo, lo.Rank())
		}
		if !hi.AtLeast(lo) || lo.AtLeast(hi) {
			t.Fatalf("AtLeast order broken between %q and %q", hi, lo)
		}
		if hi.Weaker(lo) != lo || lo.Weaker(hi) != lo {
			t.Fatalf("Weaker(%q, %q) != %q", hi, lo, lo)
		}
	}
}

func TestQueryNormalized(t *testing.T) {
	impact := (graph.Query{Op: graph.OpImpact}).Normalized()
	if impact.Depth != 2 || impact.MinTier != graph.TierInferred || impact.Sync != graph.SyncAuto {
		t.Fatalf("impact defaults = %+v", impact)
	}
	if impact.MaxParts != 5 || impact.MaxPackages != 15 || impact.TargetLines != 1500 || impact.Limit != 200 {
		t.Fatalf("impact numeric defaults = %+v", impact)
	}

	callers := (graph.Query{Op: graph.OpCallers}).Normalized()
	if callers.Depth != 1 {
		t.Fatalf("callers default depth = %d, want 1", callers.Depth)
	}
	overlaps := (graph.Query{Op: graph.OpOverlaps}).Normalized()
	if overlaps.Depth != 0 {
		t.Fatalf("overlaps default depth = %d, want 0", overlaps.Depth)
	}

	orig := graph.Query{Op: graph.OpImpact, Depth: graph.Unbounded, Limit: graph.Unbounded, MinTier: graph.TierExact}
	norm := orig.Normalized()
	if norm.Depth != graph.Unbounded || norm.Limit != graph.Unbounded || norm.MinTier != graph.TierExact {
		t.Fatalf("Normalized overwrote explicit values: %+v", norm)
	}
	if orig.Sync != "" {
		t.Fatal("Normalized mutated receiver")
	}
}
