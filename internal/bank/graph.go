package bank

import (
	"cmp"
	"context"
	"encoding/json"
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

// expandNeighbors adds 1-hop linked notes from the top recall seeds at a lower graph weight than direct matches.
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
	seen := make(map[neighborEdge]bool, len(edges))
	for _, e := range edges {
		if seedSet[e.doc] || seen[e] {
			continue
		}
		seen[e] = true
		c := get(cands, e.doc)
		c.neighbor++
		c.hit.MatchedLinks = append(c.hit.MatchedLinks, memo.LinkRef{
			Kind: memo.LinkKind(e.kind), Target: e.target, SourceDoc: memo.DocID(e.doc),
		})
	}
	return nil
}

func topSeeds(cands map[string]*candidate, lex []string) []string {
	seeds := make([]string, 0, min(neighborSeedLimit, len(cands)))
	add := func(p string) {
		if len(seeds) < neighborSeedLimit && !slices.Contains(seeds, p) {
			seeds = append(seeds, p)
		}
	}
	for _, p := range lex {
		add(p)
	}
	direct := make([]*candidate, 0, len(cands))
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

// queryNeighborEdges finds notes linked to or from seeds by wikilink or shared pkg/file/sym ref, via indexed lookups.
func (s *Store) queryNeighborEdges(ctx context.Context, seeds []string) ([]neighborEdge, error) {
	seedSet := make(map[string]bool, len(seeds))
	for _, p := range seeds {
		seedSet[p] = true
	}
	outNotes, codeTargets, err := s.loadSeedLinks(ctx, seeds)
	if err != nil {
		return nil, err
	}
	seedTargets, nameByTarget, err := s.loadSeedTargets(ctx, seeds)
	if err != nil {
		return nil, err
	}
	var out []neighborEdge
	if len(outNotes) > 0 {
		edges, err := s.queryOutgoingNotes(ctx, outNotes, seedSet)
		if err != nil {
			return nil, err
		}
		out = append(out, edges...)
	}
	if len(seedTargets) > 0 {
		edges, err := s.queryIncomingNotes(ctx, seedTargets, nameByTarget, seedSet)
		if err != nil {
			return nil, err
		}
		out = append(out, edges...)
	}
	if len(codeTargets) > 0 {
		edges, err := s.queryCoCitedCode(ctx, codeTargets, seedSet)
		if err != nil {
			return nil, err
		}
		out = append(out, edges...)
	}
	return out, nil
}

type codeTarget struct {
	kind, target string
}

func (s *Store) loadSeedLinks(ctx context.Context, seeds []string) (map[string][]string, []codeTarget, error) {
	args := make([]any, len(seeds))
	for i, p := range seeds {
		args[i] = p
	}
	rows, err := s.db.QueryContext(ctx, `SELECT doc, kind, target FROM links WHERE doc IN (`+marks(len(seeds))+`)`, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("bank: seed links: %w", err)
	}
	defer func() { _ = rows.Close() }()
	outNotes := map[string][]string{}
	seenCode := map[codeTarget]bool{}
	var code []codeTarget
	var doc, kind, target string
	for rows.Next() {
		if err := rows.Scan(&doc, &kind, &target); err != nil {
			return nil, nil, err
		}
		switch kind {
		case "note":
			outNotes[target] = append(outNotes[target], doc)
		case "pkg", "file", "sym":
			ct := codeTarget{kind: kind, target: target}
			if !seenCode[ct] {
				seenCode[ct] = true
				code = append(code, ct)
			}
		}
	}
	return outNotes, code, rows.Err()
}

func (s *Store) loadSeedTargets(ctx context.Context, seeds []string) ([]string, map[string]string, error) {
	args := make([]any, len(seeds))
	for i, p := range seeds {
		args[i] = p
	}
	rows, err := s.db.QueryContext(ctx, `SELECT path, name FROM docs WHERE path IN (`+marks(len(seeds))+`)`, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("bank: seed names: %w", err)
	}
	defer func() { _ = rows.Close() }()
	nameByTarget := make(map[string]string, len(seeds)*3)
	targets := make([]string, 0, len(seeds)*3)
	add := func(t, name string) {
		if t != "" && nameByTarget[t] == "" {
			nameByTarget[t] = name
			targets = append(targets, t)
		}
	}
	var p, name string
	for rows.Next() {
		if err := rows.Scan(&p, &name); err != nil {
			return nil, nil, err
		}
		add(name, name)
		add(p, name)
		add(strings.TrimSuffix(p, ".md"), name)
	}
	return targets, nameByTarget, rows.Err()
}

func (s *Store) queryOutgoingNotes(ctx context.Context, outNotes map[string][]string, seedSet map[string]bool) ([]neighborEdge, error) {
	names := make([]string, 0, len(outNotes))
	paths := make([]string, 0, len(outNotes)*2)
	for t := range outNotes {
		names = append(names, t)
		paths = append(paths, t)
		if !strings.HasSuffix(t, ".md") {
			paths = append(paths, t+".md")
		}
	}
	args := make([]any, 0, len(names)+len(paths))
	for _, n := range names {
		args = append(args, n)
	}
	for _, p := range paths {
		args = append(args, p)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT path, name FROM docs
		WHERE kind = 'note' AND path NOT LIKE 'archive/%'
		  AND (name IN (`+marks(len(names))+`) OR path IN (`+marks(len(paths))+`))`, args...)
	if err != nil {
		return nil, fmt.Errorf("bank: outgoing neighbors: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []neighborEdge
	var p, name string
	for rows.Next() {
		if err := rows.Scan(&p, &name); err != nil {
			return nil, err
		}
		if seedSet[p] {
			continue
		}
		for _, key := range []string{name, p, strings.TrimSuffix(p, ".md")} {
			for _, src := range outNotes[key] {
				out = append(out, neighborEdge{doc: p, kind: "note", target: src})
			}
		}
	}
	return out, rows.Err()
}

func (s *Store) queryIncomingNotes(ctx context.Context, targets []string, nameByTarget map[string]string, seedSet map[string]bool) ([]neighborEdge, error) {
	args := make([]any, 0, len(targets)+len(seedSet))
	for _, t := range targets {
		args = append(args, t)
	}
	for p := range seedSet {
		args = append(args, p)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT l.doc, l.target FROM links l
		JOIN docs ld ON ld.path = l.doc AND ld.kind = 'note' AND ld.path NOT LIKE 'archive/%'
		WHERE l.kind = 'note' AND l.target IN (`+marks(len(targets))+`)
		  AND l.doc NOT IN (`+marks(len(seedSet))+`)
		ORDER BY l.doc LIMIT 32`, args...)
	if err != nil {
		return nil, fmt.Errorf("bank: incoming neighbors: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]neighborEdge, 0, 32)
	var doc, target string
	for rows.Next() {
		if err := rows.Scan(&doc, &target); err != nil {
			return nil, err
		}
		out = append(out, neighborEdge{doc: doc, kind: "note", target: nameByTarget[target]})
	}
	return out, rows.Err()
}

// queryCoCitedCode passes the code targets as one JSON array, so no OR chain outgrows SQLite's expression depth.
func (s *Store) queryCoCitedCode(ctx context.Context, code []codeTarget, seedSet map[string]bool) ([]neighborEdge, error) {
	pairs := make([][2]string, len(code))
	for i, ct := range code {
		pairs[i] = [2]string{ct.kind, ct.target}
	}
	raw, err := json.Marshal(pairs)
	if err != nil {
		return nil, fmt.Errorf("bank: co-cited targets: %w", err)
	}
	args := make([]any, 0, 1+len(seedSet))
	args = append(args, string(raw))
	for p := range seedSet {
		args = append(args, p)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT l.doc, l.kind, l.target FROM links l
		JOIN docs ld ON ld.path = l.doc AND ld.kind = 'note' AND ld.path NOT LIKE 'archive/%'
		WHERE (l.kind, l.target) IN (SELECT json_extract(value, '$[0]'), json_extract(value, '$[1]') FROM json_each(?))
		  AND l.doc NOT IN (`+marks(len(seedSet))+`)
		ORDER BY l.doc LIMIT 32`, args...)
	if err != nil {
		return nil, fmt.Errorf("bank: co-cited neighbors: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]neighborEdge, 0, 32)
	var e neighborEdge
	for rows.Next() {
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
		UNION ALL
		SELECT l.doc, d.name FROM links l
		  JOIN docs src ON src.path = l.doc AND src.kind = 'note' AND src.path NOT LIKE 'archive/%'
		  JOIN docs d ON d.kind = 'note' AND d.name = l.target AND d.path NOT LIKE 'archive/%'
		 WHERE l.kind = 'note' AND l.doc <> d.path
		UNION ALL
		SELECT l.doc, d.name FROM links l
		  JOIN docs src ON src.path = l.doc AND src.kind = 'note' AND src.path NOT LIKE 'archive/%'
		  JOIN docs d ON d.kind = 'note' AND d.path = l.target || '.md' AND d.path NOT LIKE 'archive/%'
		 WHERE l.kind = 'note' AND l.doc <> d.path`)
	if err != nil {
		return nil, fmt.Errorf("bank: read index links: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string][]string{}
	var doc, name string
	for rows.Next() {
		if err := rows.Scan(&doc, &name); err != nil {
			return nil, err
		}
		if name != strings.TrimSuffix(path.Base(doc), ".md") && !slices.Contains(out[doc], name) {
			out[doc] = append(out[doc], name)
		}
	}
	for doc, names := range out {
		slices.Sort(names)
		if len(names) > indexLinksCap {
			out[doc] = names[:indexLinksCap]
		}
	}
	return out, rows.Err()
}
