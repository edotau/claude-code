package bank

import (
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/memo"
)

func TestRecallExpandsOneHopGraphNeighbors(t *testing.T) {
	s := newBank(t)
	putNote(t, s, "notes/seed.md", "---\nname: Seed\ndescription: Primary entry\nmetadata:\n"+
		"  type: reference\n  repo: alpha\n---\n\nUnique zephyr architecture note linking [[Outgoing]] and `pkg:internal/alpha`.\n")
	putNote(t, s, "notes/outgoing.md", "---\nname: Outgoing\ndescription: Linked target\nmetadata:\n"+
		"  type: reference\n  repo: alpha\n---\n\nDetails about downstream storage.\n")
	putNote(t, s, "notes/backlink.md", "---\nname: Backlink\ndescription: Points back to seed\nmetadata:\n"+
		"  type: reference\n  repo: alpha\n---\n\nSee [[Seed]] for the overview.\n")
	putNote(t, s, "notes/cocited.md", "---\nname: CoCited\ndescription: Shares code package\nmetadata:\n"+
		"  type: reference\n  repo: alpha\n---\n\nInvariants for `pkg:internal/alpha`.\n")
	putNote(t, s, "notes/other-repo.md", "---\nname: OtherRepo\ndescription: Different repo\nmetadata:\n"+
		"  type: reference\n  repo: beta\n---\n\nSee [[Seed]] and `pkg:internal/alpha`.\n")
	reindexBank(t, s, 5, 5, 0, 0)

	res, err := s.Recall(t.Context(), memo.RecallRequest{Query: "zephyr", Repo: "alpha", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) < 4 || res.Hits[0].Path != "notes/seed.md" {
		t.Fatalf("Recall hits = %+v, want seed first followed by 3 alpha neighbors", res.Hits)
	}
	got := map[string]memo.RecallHit{}
	for _, h := range res.Hits {
		got[h.Path] = h
	}
	for _, want := range []string{"notes/outgoing.md", "notes/backlink.md", "notes/cocited.md"} {
		h, ok := got[want]
		if !ok || h.GraphScore <= 0 || len(h.MatchedLinks) == 0 {
			t.Errorf("neighbor %s = (%+v, ok=%t), want GraphScore > 0 and MatchedLinks", want, h, ok)
		}
	}
	if _, leaked := got["notes/other-repo.md"]; leaked {
		t.Fatalf("other-repo neighbor leaked into alpha recall: %+v", got["notes/other-repo.md"])
	}

	noGraph, err := s.Recall(t.Context(), memo.RecallRequest{
		Query: "zephyr", Repo: "alpha", Limit: 10, Weights: memo.RecallWeights{Graph: -1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(noGraph.Hits) != 1 || noGraph.Hits[0].Path != "notes/seed.md" {
		t.Fatalf("Recall with Graph=-1 = %+v, want only direct lexical hit", noGraph.Hits)
	}
}

func TestIndexPopulatesAndRendersNoteLinks(t *testing.T) {
	s := newBank(t)
	putNote(t, s, "notes/alpha.md", "---\nname: Alpha\ndescription: Root note\nmetadata:\n"+
		"  type: reference\n---\n\nLinks [[Alpha]] (self) [[Beta]] and [gamma](gamma.md).\n")
	putNote(t, s, "notes/beta.md", "---\nname: Beta\ndescription: First neighbor\nmetadata:\n"+
		"  type: reference\n---\n\nBody.\n")
	putNote(t, s, "notes/gamma.md", "---\nname: Gamma\ndescription: Second neighbor\nmetadata:\n"+
		"  type: reference\n---\n\nBody.\n")
	reindexBank(t, s, 3, 3, 0, 0)

	idx, err := s.Index(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var alphaLinks []string
	for _, sec := range idx.Sections {
		for _, row := range sec.Rows {
			if row.Path == "notes/alpha.md" {
				alphaLinks = row.Links
			}
		}
	}
	if !slices.Equal(alphaLinks, []string{"Beta", "Gamma"}) {
		t.Fatalf("Alpha row.Links = %v, want [Beta Gamma]", alphaLinks)
	}
	rendered := RenderIndex(idx, 0)
	if !strings.Contains(rendered, "- [Alpha](notes/alpha.md) — Root note → Beta, Gamma\n") {
		t.Fatalf("rendered MEMORY.md missing inline links:\n%s", rendered)
	}
}
