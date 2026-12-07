package graph_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/graph"
)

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
