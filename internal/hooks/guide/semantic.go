package guide

import (
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/platform/semroute"
	"github.com/edotau/claude-code/internal/tools/instruction"
)

// semanticExcerptBytes bounds the section text embedded per hit; the heading and first paragraph carry the topic.
const semanticExcerptBytes = 700

// semanticShortlist replaces stage 1's Jev skim with cosine ranking when the skill_suggest contract turns it on
// (semantic_shortlist > 0) and the table is installed. Calibration on 47 replayed prompts (plan Phase 2): Jev's own
// top pick was inside the cosine top 3 every time, while cosine's top 1 matched it 57 % of the time, so cosine cuts
// the list and stage 2's Jev verify still makes the pick. ok is false when the caller should use the full Jev path.
func semanticShortlist(
	table *semroute.Table, contract jev.Contract, prompt string, hits []instruction.Hit,
) (shortlist []instruction.Hit, ok bool) {
	if table == nil || contract.Threshold("semantic_shortlist", 0) <= 0 {
		return nil, false
	}
	q := table.Embed(prompt)
	if q == nil {
		return nil, false
	}
	byID := make(map[string]instruction.Hit, len(hits))
	routes := make([]semroute.Route, 0, len(hits))
	for _, h := range hits {
		id := string(h.Section.ID)
		byID[id] = h
		routes = append(routes, semroute.Route{Key: id, Vec: table.Embed(sectionText(h.Section))})
	}
	ranked := semroute.Rank(q, routes)
	n := min(max(int(contract.Threshold("shortlist", defaultShortlist)), 1), len(ranked))
	shortlist = make([]instruction.Hit, n)
	for i := range n {
		shortlist[i] = byID[ranked[i].Key]
	}
	return shortlist, true
}

func sectionText(s instruction.Section) string {
	body := s.Body
	if len(body) > semanticExcerptBytes {
		body = body[:semanticExcerptBytes]
	}
	return s.Title + " " + s.Heading + " " + body
}

// semanticTable is the process-wide table under stateDir, or nil when install has not written one.
func semanticTable(stateDir string) *semroute.Table {
	if stateDir == "" {
		return nil
	}
	t, err := semroute.Shared(semroute.DefaultPath(stateDir))
	if err != nil {
		return nil
	}
	return t
}
