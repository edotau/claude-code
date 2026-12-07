package bank

import (
	"cmp"
	"context"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/memo"
)

const (
	neighborSeedLimit = 8
	indexLinksCap     = 3
)

type neighborEdge struct {
	doc    string
	kind   string
	target string
}

// expandNeighbors pulls 1-hop connected notes (wikilinks, backlinks, and co-cited code links) from the top direct
// recall seeds so related notes join the candidate set at a lower graph weight than direct matches.
func (s *Store) expandNeighbors(ctx context.Context, cands map[string]*candidate, lex []string) error {
	seeds := topSeeds(cands, lex)
	if len(seeds) == 0 {
		return nil
	}
	edges, err := s.queryNeighborEdges(ctx, seeds)
	if err != nil {
		return err
	}
	seedSet := make(map[string]bool, len(seeds))
	for _, p := range seeds {
		seedSet[p] = true
	}
	for _, e := range edges {
		if seedSet[e.doc] {
			continue
		}
		c := get(cands, e.doc)
		c.neighbor++
		c.hit.MatchedLinks = append(c.hit.MatchedLinks, memo.LinkRef{
			Kind: memo.LinkKind(e.kind), Target: e.target, SourceDoc: memo.DocID(e.doc),
		})
	}
	return nil
}

func topSeeds(cands map[string]*candidate, lex []string) []string {
	var seeds []string
	add := func(p string) {
		if len(seeds) < neighborSeedLimit && !slices.Contains(seeds, p) {
			seeds = append(seeds, p)
		}
	}
	for _, p := range lex {
		add(p)
	}
	var direct []*candidate
	for _, c := range cands {
		if c.graph > 0 {
			direct = append(direct, c)
		}
	}
	slices.SortFunc(direct, func(a, b *candidate) int {
		return cmp.Or(cmp.Compare(b.graph, a.graph), cmp.Compare(a.hit.Path, b.hit.Path))
	})
	for _, c := range direct {
		add(c.hit.Path)
	}
	return seeds
}

// queryNeighborEdges finds notes linked to or from seeds via wikilinks (kind='note') or shared pkg/file/sym refs.
// Separate equality branches hit docs_note_name/docs_note_path partial indexes instead of scanning archive records.
func (s *Store) queryNeighborEdges(ctx context.Context, seeds []string) ([]neighborEdge, error) {
	m := marks(len(seeds))
	args := make([]any, 0, len(seeds)*7)
	for range 7 {
		for _, p := range seeds {
			args = append(args, p)
		}
	}
	query := `
		SELECT d.path, 'note', l.doc FROM links l JOIN docs d ON d.kind = 'note' AND d.path = l.target
		 WHERE l.kind = 'note' AND d.path NOT LIKE 'archive/%' AND l.doc IN (` + m + `)
		UNION
		SELECT d.path, 'note', l.doc FROM links l JOIN docs d ON d.kind = 'note' AND d.name = l.target
		 WHERE l.kind = 'note' AND d.path NOT LIKE 'archive/%' AND l.doc IN (` + m + `)
		UNION
		SELECT d.path, 'note', l.doc FROM links l JOIN docs d ON d.kind = 'note' AND d.path = l.target || '.md'
		 WHERE l.kind = 'note' AND d.path NOT LIKE 'archive/%' AND l.doc IN (` + m + `)
		UNION
		SELECT l.doc, 'note', sd.name FROM docs sd JOIN links l ON l.kind = 'note' AND l.target = sd.name
		  JOIN docs ld ON ld.path = l.doc AND ld.kind = 'note' AND ld.path NOT LIKE 'archive/%' WHERE sd.path IN (` + m + `)
		UNION
		SELECT l.doc, 'note', sd.name FROM docs sd JOIN links l ON l.kind = 'note' AND l.target = sd.path
		  JOIN docs ld ON ld.path = l.doc AND ld.kind = 'note' AND ld.path NOT LIKE 'archive/%' WHERE sd.path IN (` + m + `)
		UNION
		SELECT l.doc, 'note', sd.name FROM docs sd JOIN links l ON l.kind = 'note' AND l.target = substr(sd.path, 1, length(sd.path)-3)
		  JOIN docs ld ON ld.path = l.doc AND ld.kind = 'note' AND ld.path NOT LIKE 'archive/%' WHERE sd.path IN (` + m + `)
		UNION
		SELECT l2.doc, l2.kind, l2.target
		  FROM links l1
		  CROSS JOIN links l2 ON l2.kind = l1.kind AND l2.target = l1.target AND l2.doc <> l1.doc
		  JOIN docs ld2 ON ld2.path = l2.doc AND ld2.kind = 'note' AND ld2.path NOT LIKE 'archive/%'
		 WHERE l1.doc IN (` + m + `) AND l1.kind IN ('pkg', 'file', 'sym')
		LIMIT 64`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("bank: neighbor recall: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []neighborEdge
	for rows.Next() {
		var e neighborEdge
		if err := rows.Scan(&e.doc, &e.kind, &e.target); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// loadNoteGraph reads resolved outgoing note-to-note links for MEMORY.md index rows (up to indexLinksCap per note).
func (s *Store) loadNoteGraph(ctx context.Context) (map[string][]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT l.doc, d.name FROM links l
		  JOIN docs src ON src.path = l.doc AND src.kind = 'note' AND src.path NOT LIKE 'archive/%'
		  JOIN docs d ON d.kind = 'note' AND d.path = l.target AND d.path NOT LIKE 'archive/%'
		 WHERE l.kind = 'note' AND l.doc <> d.path
		UNION
		SELECT l.doc, d.name FROM links l
		  JOIN docs src ON src.path = l.doc AND src.kind = 'note' AND src.path NOT LIKE 'archive/%'
		  JOIN docs d ON d.kind = 'note' AND d.name = l.target AND d.path NOT LIKE 'archive/%'
		 WHERE l.kind = 'note' AND l.doc <> d.path
		UNION
		SELECT l.doc, d.name FROM links l
		  JOIN docs src ON src.path = l.doc AND src.kind = 'note' AND src.path NOT LIKE 'archive/%'
		  JOIN docs d ON d.kind = 'note' AND d.path = l.target || '.md' AND d.path NOT LIKE 'archive/%'
		 WHERE l.kind = 'note' AND l.doc <> d.path
		 ORDER BY 1, 2`)
	if err != nil {
		return nil, fmt.Errorf("bank: read index links: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string][]string{}
	for rows.Next() {
		var doc, name string
		if err := rows.Scan(&doc, &name); err != nil {
			return nil, err
		}
		if len(out[doc]) < indexLinksCap && name != strings.TrimSuffix(path.Base(doc), ".md") {
			out[doc] = append(out[doc], name)
		}
	}
	return out, rows.Err()
}
