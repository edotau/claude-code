package codegraph

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
)

// sideEffectTargets is the standard-library I/O set behind `callees --side-effects` (section 5).
var sideEffectTargets = []graph.NodeID{"ext:os", "ext:os/exec", "ext:net", "ext:net/http", "ext:database/sql",
	"ext:syscall", "ext:io/ioutil"}

// edgeRow is one stored edge with its evidence file resolved.
type edgeRow struct {
	src, dst int64
	kind     graph.EdgeKind
	tier     graph.Tier
	file     string
	line     int
	count    int
	via      string
	isTest   bool
}

// edgesAt lists edges that enter (reverse) or leave one node, strongest first: a walk keeps the first edge per node.
func (idx *Index) edgesAt(ctx context.Context, id int64, reverse bool, kinds []graph.EdgeKind) ([]edgeRow, error) {
	column := "e.src"
	if reverse {
		column = "e.dst"
	}
	args := []any{id}
	for _, kind := range kinds {
		args = append(args, string(kind))
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(kinds)), ",")
	var edges []edgeRow
	err := queryRows(ctx, idx.db, `SELECT e.src, e.dst, e.kind, e.tier, COALESCE(o.path, ''), e.line, e.count, e.via,
		e.is_test FROM edges e LEFT JOIN nodes o ON o.id = e.owner WHERE `+column+` = ? AND e.kind IN (`+marks+`)
		ORDER BY e.is_test, CASE e.tier WHEN 'exact' THEN 1 WHEN 'extracted' THEN 2 WHEN 'inferred' THEN 3 ELSE 4 END,
		e.line`, args, func(rows *sql.Rows) error {
		var e edgeRow
		err := rows.Scan(&e.src, &e.dst, &e.kind, &e.tier, &e.file, &e.line, &e.count, &e.via, &e.isTest)
		edges = append(edges, e)
		return err
	})
	return edges, err
}

// edgeWalk is a breadth-first walk over stored edges; a hit keeps the weakest tier and first site on its path.
type edgeWalk struct {
	idx     *Index
	kinds   []graph.EdgeKind
	reverse bool
	depth   int
	minTier graph.Tier
	tests   bool
	seen    map[int64]bool
	tier    map[int64]graph.Tier
	hits    []rawHit
	edges   []edgeRow
}

func (idx *Index) newEdgeWalk(q graph.Query, kinds []graph.EdgeKind, reverse bool) *edgeWalk {
	if len(q.Kinds) > 0 {
		kinds = q.Kinds
	}
	return &edgeWalk{idx: idx, kinds: kinds, reverse: reverse, depth: walkDepth(q.Depth), minTier: q.MinTier,
		tests: q.Tests, seen: make(map[int64]bool), tier: make(map[int64]graph.Tier)}
}

func (w *edgeWalk) run(ctx context.Context, starts []int64) error {
	frontier := starts
	for _, id := range starts {
		w.seen[id] = true
	}
	for depth := 1; depth <= w.depth && len(frontier) > 0; depth++ {
		var next []int64
		for _, id := range frontier {
			edges, err := w.idx.edgesAt(ctx, id, w.reverse, w.kinds)
			if err != nil {
				return err
			}
			for _, edge := range edges {
				next = w.visit(next, id, depth, edge)
			}
		}
		frontier = next
	}
	return nil
}

func (w *edgeWalk) visit(next []int64, from int64, depth int, e edgeRow) []int64 {
	if !e.tier.AtLeast(w.minTier) || (e.isTest && !w.tests) {
		return next
	}
	other := e.dst
	if w.reverse {
		other = e.src
	}
	if w.seen[other] {
		return next
	}
	w.seen[other] = true
	tier := e.tier
	if prior, ok := w.tier[from]; ok {
		tier = prior.Weaker(e.tier)
	}
	w.tier[other] = tier
	w.hits = append(w.hits, rawHit{id: other, from: from, depth: depth, via: e.kind, basis: basisOf(e.kind),
		tier: tier, site: site(e.file, e.line)})
	w.edges = append(w.edges, e)
	return append(next, other)
}

func rowIDs(rows []nodeRow) []int64 {
	ids := make([]int64, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.id)
	}
	return ids
}

// opCalls answers callers and callees; side_effects keeps only calls that land in the standard-library I/O set.
func (idx *Index) opCalls(ctx context.Context, q graph.Query, res *graph.Result) error {
	starts, unresolved := idx.resolveTargets(ctx, q.Targets, q.Tests)
	res.Unresolved = unresolved
	walk := idx.newEdgeWalk(q, []graph.EdgeKind{graph.EdgeCalls}, q.Op == graph.OpCallers)
	if err := walk.run(ctx, rowIDs(starts)); err != nil {
		return err
	}
	if q.SideEffects && q.Op == graph.OpCallees {
		if err := walk.keepTargets(ctx, sideEffectTargets); err != nil {
			return err
		}
	}
	if err := idx.buildHits(ctx, walk.hits, q, res); err != nil {
		return err
	}
	return idx.attachEdges(ctx, walk.edges, q, res)
}

// keepTargets filters hits and their edges to the named nodes.
func (w *edgeWalk) keepTargets(ctx context.Context, keys []graph.NodeID) error {
	keep := make(map[int64]bool)
	for _, key := range keys {
		if row, ok := w.idx.nodeByKey(ctx, string(key)); ok {
			keep[row.id] = true
		}
	}
	w.hits = slices.DeleteFunc(w.hits, func(h rawHit) bool { return !keep[h.id] })
	w.edges = slices.DeleteFunc(w.edges, func(e edgeRow) bool { return !keep[e.dst] })
	return ctx.Err()
}

// attachEdges returns the walked edges themselves, which carry via (the external function a call lands on).
func (idx *Index) attachEdges(ctx context.Context, edges []edgeRow, q graph.Query, res *graph.Result) error {
	edges, _ = limitRows(edges, q.Limit, 0)
	var ids []int64
	for _, e := range edges {
		ids = append(ids, e.src, e.dst)
	}
	slices.Sort(ids)
	nodes, err := idx.nodesByID(ctx, slices.Compact(ids))
	if err != nil {
		return err
	}
	for _, e := range edges {
		res.Edges = append(res.Edges, graph.Edge{From: nodes[e.src].node.ID, To: nodes[e.dst].node.ID, Kind: e.kind,
			Tier: e.tier, File: e.file, Line: e.line, Count: e.count, Via: e.via, IsTest: e.isTest})
	}
	return nil
}

// opImplementers lists types for an interface target and interfaces for a type target.
func (idx *Index) opImplementers(ctx context.Context, q graph.Query, res *graph.Result) error {
	starts, unresolved := idx.resolveTargets(ctx, q.Targets, q.Tests)
	res.Unresolved = unresolved
	var interfaces, types []int64
	for _, row := range starts {
		if row.node.SymKind == graph.SymInterface {
			interfaces = append(interfaces, row.id)
		} else {
			types = append(types, row.id)
		}
	}
	q.Depth, q.Kinds = 1, nil
	var hits []rawHit
	for _, side := range []struct {
		ids     []int64
		reverse bool
	}{{interfaces, true}, {types, false}} {
		walk := idx.newEdgeWalk(q, []graph.EdgeKind{graph.EdgeImplements}, side.reverse)
		if err := walk.run(ctx, side.ids); err != nil {
			return err
		}
		hits = append(hits, walk.hits...)
	}
	return idx.buildHits(ctx, hits, q, res)
}

// opSymbol lists symbol nodes matching each target by id, qualified name or bare name.
func (idx *Index) opSymbol(ctx context.Context, q graph.Query, res *graph.Result) error {
	seen := make(map[int64]bool)
	var nodes []graph.Node
	for _, target := range q.Targets {
		matched := 0
		for _, row := range idx.resolveAll(ctx, target) {
			n := row.node
			if n.Kind != graph.NodeSymbol || (q.SymKind != "" && n.SymKind != q.SymKind) || (n.IsTest && !q.Tests) {
				continue
			}
			matched++
			if !seen[row.id] {
				seen[row.id] = true
				nodes = append(nodes, n)
			}
		}
		if matched == 0 {
			res.Unresolved = append(res.Unresolved, idx.unresolvedNote(ctx, target))
		}
	}
	slices.SortFunc(nodes, func(a, b graph.Node) int { return strings.Compare(string(a.ID), string(b.ID)) })
	res.Nodes, res.More = limitRows(nodes, q.Limit, res.More)
	return nil
}
