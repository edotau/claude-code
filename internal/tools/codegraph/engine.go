package codegraph

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/tools/codegraph/extract"
	"github.com/edotau/claude-code/internal/tools/codegraph/layers"
)

// maxWalkDepth caps "unbounded" traversals so a cyclic or very deep graph still answers.
const maxWalkDepth = 20

// idBatch keeps IN lists below SQLite's bound-variable limit.
const idBatch = 500

type opFunc func(*Index, context.Context, graph.Query, *graph.Result) error

func opTable() map[graph.Op]opFunc {
	return map[graph.Op]opFunc{
		graph.OpStats:        (*Index).opStats,
		graph.OpSymbol:       (*Index).opSymbol,
		graph.OpCallers:      (*Index).opCalls,
		graph.OpCallees:      (*Index).opCalls,
		graph.OpImplementers: (*Index).opImplementers,
		graph.OpDependents:   (*Index).opPackages,
		graph.OpDependencies: (*Index).opPackages,
		graph.OpImpact:       (*Index).opImpact,
		graph.OpCycles:       (*Index).opCycles,
		graph.OpCheck:        (*Index).opCheck,
		graph.OpView:         (*Index).opView,
		graph.OpSplit:        (*Index).opSplit,
		graph.OpOverlaps:     (*Index).opOverlaps,
		graph.OpChunks:       (*Index).opChunks,
		graph.OpSlice:        (*Index).opSlice,
	}
}

// Query answers one typed request; every result carries the snapshot it was computed against.
func (idx *Index) Query(ctx context.Context, q graph.Query) (graph.Result, error) {
	q = q.Normalized()
	res := graph.Result{Schema: resultSchema, Op: q.Op}
	handler, ok := opTable()[q.Op]
	if !ok {
		return res, fmt.Errorf("codegraph: unknown op %q", q.Op)
	}
	if err := idx.syncFor(ctx, q, &res); err != nil {
		return res, err
	}
	if res.Snapshot.Root == "" && (q.Op == graph.OpCheck || q.Op == graph.OpView || q.Op == graph.OpStats) {
		return idx.sourceReport(ctx, q, res, handler)
	}
	if res.Snapshot.Root == "" {
		snapshot, err := idx.snapshot(ctx)
		if err != nil {
			return res, err
		}
		res.Snapshot = snapshot
	}
	if err := handler(idx, ctx, q, &res); err != nil {
		return res, fmt.Errorf("codegraph %s: %w", q.Op, err)
	}
	return res, nil
}

// sourceReport reads the SQLite snapshot while the independent layer scan reads the checkout.
func (idx *Index) sourceReport(ctx context.Context, q graph.Query, res graph.Result, handler opFunc) (graph.Result, error) {
	var snapshot graph.Snapshot
	var snapshotErr error
	var group sync.WaitGroup
	group.Go(func() { snapshot, snapshotErr = idx.snapshot(ctx) })
	report := res
	err := handler(idx, ctx, q, &report)
	group.Wait()
	if snapshotErr != nil {
		return res, snapshotErr
	}
	if report.Snapshot.RulesHash != "" {
		snapshot.RulesHash = report.Snapshot.RulesHash
	}
	report.Snapshot = snapshot
	if err != nil {
		return report, fmt.Errorf("codegraph %s: %w", q.Op, err)
	}
	return report, nil
}

// syncFor skips check and view, and avoids full sync on OpSlice file targets or syntax-only symbol lookups.
func (idx *Index) syncFor(ctx context.Context, q graph.Query, res *graph.Result) error {
	if q.Sync == graph.SyncSkip || q.Op == graph.OpCheck || q.Op == graph.OpView {
		return nil
	}
	if q.Op == graph.OpSlice && q.Sync != graph.SyncFull && IsDirectSliceQuery(idx.root, q) {
		return nil
	}
	if idx.readOnly {
		res.Notes = append(res.Notes, "index is open read-only; sync skipped")
		return nil
	}
	opts := SyncOptions{Full: q.Sync == graph.SyncFull, ReadOnlySync: q.ReadOnlySync, NoHistory: q.NoHistory}
	if q.Op == graph.OpSlice && q.Sync == graph.SyncAuto {
		opts.SyntaxOnly = true
		opts.NoHistory = true
	}
	report, err := idx.Sync(ctx, opts)
	if err == nil {
		res.Snapshot = report.Snapshot
	}
	res.Notes = append(res.Notes, report.Notes...)
	return err
}

// snapshot can skip SQL for a read-only checkout without a database, whose in-memory index is always empty.
func (idx *Index) snapshot(ctx context.Context) (graph.Snapshot, error) {
	snap := graph.Snapshot{Root: idx.root, Langs: make(map[graph.Lang]int)}
	if rules, ok := idx.fileRules(); ok {
		snap.RulesHash = rules.Hash
	}
	if idx.readOnly && idx.dbPath == "" {
		return snap, ctx.Err()
	}
	meta, err := readMeta(ctx, idx.db)
	if err != nil {
		return graph.Snapshot{}, err
	}
	snap.Module, snap.Head, snap.Context = meta[metaModule], meta[metaHead], meta[metaContext]
	snap.Dirty, snap.Truncated = meta[metaDirty] == "1", meta[metaTruncated] == "1"
	snap.SyncedAt, _ = time.Parse(time.RFC3339Nano, meta[metaSyncedAt])
	snap.DroppedCalls, _ = strconv.Atoi(meta[metaDroppedCalls])
	err = idx.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM files),
		(SELECT COUNT(*) FROM nodes WHERE id IN (SELECT id FROM nodes WHERE kind = 'package') AND origin = 'local' AND lang <> 'markdown'),
		(SELECT COUNT(*) FROM nodes WHERE kind = 'symbol'),
		(SELECT COUNT(*) FROM edges),
		(SELECT COUNT(*) FROM packages WHERE typed = 1),
		(SELECT COUNT(*) FROM files fl CROSS JOIN nodes f ON f.id = fl.node JOIN packages p ON p.node = f.pkg
		   WHERE p.typed = 1 AND f.lang = 'go' AND fl.state IN ('extracted', 'unparsed'))`).Scan(
		&snap.Files, &snap.Packages, &snap.Symbols, &snap.Edges, &snap.TypedPackages, &snap.FallbackFiles)
	if err != nil {
		return snap, err
	}
	err = queryRows(ctx, idx.db, "SELECT lang, COUNT(*) FROM nodes WHERE id IN (SELECT id FROM nodes WHERE kind = 'file') GROUP BY lang", nil,
		func(rows *sql.Rows) error {
			var lang string
			var count int
			if err := rows.Scan(&lang, &count); err != nil {
				return err
			}
			snap.Langs[graph.Lang(lang)] = count
			return nil
		})
	if err != nil {
		return snap, err
	}
	current, stored, err := idx.packageState(ctx)
	if err != nil {
		return snap, err
	}
	snap.StalePackages = len(dirtyPackages(current, stored))
	return snap, nil
}

// nodeRow pairs a decoded node with the row ids traversals need.
type nodeRow struct {
	id, pkgID, fileID int64
	node              graph.Node
}

const nodeSelect = `SELECT n.id, COALESCE(n.pkg, 0), COALESCE(n.file, 0), n.key, n.kind, n.name, n.lang, n.origin,
	n.path, n.sym_kind, n.recv, n.exported, n.line, n.end_line, n.sig, n.is_test, COALESCE(p.key, ''),
	COALESCE(f.path, ''), COALESCE(fl.lines, 0), COALESCE(fl.generated, 0), COALESCE(pk.typed, 0)
	FROM nodes n LEFT JOIN nodes p ON p.id = n.pkg LEFT JOIN nodes f ON f.id = n.file
	LEFT JOIN files fl ON fl.node = n.id LEFT JOIN packages pk ON pk.node = n.id `

// nodesWhere runs a fixed WHERE clause written in this package; values always travel as arguments.
func (idx *Index) nodesWhere(ctx context.Context, where string, args ...any) ([]nodeRow, error) {
	rules, hasRules := idx.fileRules()
	var result []nodeRow
	err := queryRows(ctx, idx.db, nodeSelect+where, args, func(rows *sql.Rows) error {
		var row nodeRow
		var n graph.Node
		var symFile string
		var nodePath string
		err := rows.Scan(&row.id, &row.pkgID, &row.fileID, &n.ID, &n.Kind, &n.Name, &n.Lang, &n.Origin, &nodePath,
			&n.SymKind, &n.Recv, &n.Exported, &n.Line, &n.EndLine, &n.Sig, &n.IsTest, &n.Pkg, &symFile, &n.Lines,
			&n.Generated, &n.Typed)
		if err != nil {
			return err
		}
		n.File = symFile
		row.node = idx.decorate(n, nodePath, rules, hasRules)
		result = append(result, row)
		return nil
	})
	return result, err
}

// decorate fills the fields derived at query time: import path, fully qualified name and layer.
func (idx *Index) decorate(n graph.Node, nodePath string, rules graph.Rules, hasRules bool) graph.Node {
	dir := ""
	switch n.Kind {
	case graph.NodePackage:
		n.Path, n.ImportPath = nodePath, nodePath
		if n.Origin == graph.OriginLocal {
			dir, n.ImportPath = nodePath, idx.importPath(nodePath)
		}
	case graph.NodeFile:
		n.Path, dir = nodePath, n.Pkg.Value()
	case graph.NodeSymbol:
		dir = n.Pkg.Value()
		suffix := strings.TrimPrefix(string(n.ID), "sym:"+dir+".")
		if imp := idx.importPath(dir); imp != "" {
			n.FQN = imp + "." + suffix
		}
	}
	if hasRules && dir != "" {
		if asg, ok := layers.Assign(rules, dir); ok {
			n.Layer = asg.Layer.Name
		}
	}
	return n
}

func (idx *Index) importPath(dir string) string {
	switch {
	case idx.module == "":
		return ""
	case dir == ".":
		return idx.module
	}
	return idx.module + "/" + dir
}

func (idx *Index) nodeByKey(ctx context.Context, key string) (nodeRow, bool) {
	rows, err := idx.nodesWhere(ctx, "WHERE n.key = ?", key)
	if err != nil || len(rows) == 0 {
		return nodeRow{}, false
	}
	return rows[0], true
}

// nodesByID loads rows in batches below SQLite's bound-variable limit.
func (idx *Index) nodesByID(ctx context.Context, ids []int64) (map[int64]nodeRow, error) {
	result := make(map[int64]nodeRow, len(ids))
	for chunk := range slices.Chunk(ids, idBatch) {
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		marks := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		rows, err := idx.nodesWhere(ctx, "WHERE n.id IN ("+marks+")", args...)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			result[row.id] = row
		}
	}
	return result, nil
}

func (idx *Index) fileCount(ctx context.Context) (int, error) {
	var files int
	err := idx.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM files").Scan(&files)
	return files, err
}

// pkgEdges is the package roll-up of imports in the host build context; it must equal `go list` for Go packages.
func (idx *Index) pkgEdges(ctx context.Context, tests, external bool) ([]graph.PkgEdge, error) {
	files, err := idx.fileCount(ctx)
	if err != nil {
		return nil, err
	}
	if files == 0 {
		// A never-synced index (sync skip) still answers from source, at the cost of one import scan.
		rules, _ := idx.fileRules()
		// Parse failures only shrink the scan; the edges that were read are still true.
		scan, _ := extract.ScanImports(ctx, idx.root, rules.Ignore, tests)
		return scan.PkgEdges, ctx.Err()
	}
	var edges []graph.PkgEdge
	err = queryRows(ctx, idx.db, `SELECT sp.key, d.key, COUNT(DISTINCT e.src), SUM(e.count), e.is_test
		FROM edges e JOIN nodes f ON f.id = e.src JOIN files fl ON fl.node = f.id
		JOIN nodes sp ON sp.id = f.pkg JOIN nodes d ON d.id = e.dst
		WHERE e.kind = 'imports' AND fl.state <> 'excluded' AND sp.id <> d.id AND d.kind = 'package'
		  AND (? OR e.is_test = 0) AND (? OR d.origin = 'local')
		GROUP BY sp.id, d.id, e.is_test ORDER BY sp.key, d.key, e.is_test`,
		[]any{boolInt(tests), boolInt(external)}, func(rows *sql.Rows) error {
			var edge graph.PkgEdge
			if err := rows.Scan(&edge.From, &edge.To, &edge.Files, &edge.Sites, &edge.IsTest); err != nil {
				return err
			}
			edges = append(edges, edge)
			return nil
		})
	return edges, err
}

// importGraph maps each local package directory to the sorted local directories it imports.
func (idx *Index) importGraph(ctx context.Context, tests bool) (map[string][]string, error) {
	edges, err := idx.pkgEdges(ctx, tests, false)
	if err != nil {
		return nil, err
	}
	adj := make(map[string][]string)
	for _, edge := range edges {
		if edge.From.Prefix() == "pkg" && edge.To.Prefix() == "pkg" {
			adj[edge.From.Value()] = append(adj[edge.From.Value()], edge.To.Value())
		}
	}
	for from, to := range adj {
		slices.Sort(to)
		adj[from] = slices.Compact(to)
	}
	return adj, nil
}

// rawHit is a traversal result before node rows are loaded.
type rawHit struct {
	id, from int64
	depth    int
	via      graph.EdgeKind
	basis    graph.Basis
	tier     graph.Tier
	site     string
}

func basisOf(kind graph.EdgeKind) graph.Basis {
	switch kind {
	case graph.EdgeImports, graph.EdgeDeclares:
		return graph.BasisStructural
	case graph.EdgeCoChange:
		return graph.BasisHistorical
	}
	return graph.BasisSemantic
}

func basisRank(b graph.Basis) int {
	switch b {
	case graph.BasisStructural:
		return 0
	case graph.BasisSemantic:
		return 1
	}
	return 2
}

// walkDepth maps graph.Unbounded (any depth below 1) and oversize depths to the cap.
func walkDepth(depth int) int {
	if depth <= 0 || depth > maxWalkDepth {
		return maxWalkDepth
	}
	return depth
}

func site(file string, line int) string {
	if file == "" {
		return ""
	}
	return fmt.Sprintf("%s:%d", file, line)
}

// buildHits loads nodes, drops test nodes unless asked, orders by depth, basis and id, and applies the row limit.
func (idx *Index) buildHits(ctx context.Context, raw []rawHit, q graph.Query, res *graph.Result) error {
	ids := make([]int64, 0, 2*len(raw))
	for _, hit := range raw {
		ids = append(ids, hit.id, hit.from)
	}
	slices.Sort(ids)
	nodes, err := idx.nodesByID(ctx, slices.Compact(ids))
	if err != nil {
		return err
	}
	var hits []graph.Hit
	for _, hit := range raw {
		row, ok := nodes[hit.id]
		if !ok || (row.node.IsTest && !q.Tests) {
			continue
		}
		hits = append(hits, graph.Hit{Node: row.node, Depth: hit.depth, Via: hit.via, Basis: hit.basis,
			From: nodes[hit.from].node.ID, Tier: hit.tier, Site: hit.site})
	}
	slices.SortStableFunc(hits, func(a, b graph.Hit) int {
		if a.Depth != b.Depth {
			return a.Depth - b.Depth
		}
		if c := basisRank(a.Basis) - basisRank(b.Basis); c != 0 {
			return c
		}
		return strings.Compare(string(a.Node.ID), string(b.Node.ID))
	})
	res.Hits, res.More = limitRows(hits, q.Limit, res.More)
	return nil
}

// limitRows treats graph.Unbounded (any limit below 1) as no limit.
func limitRows[T any](rows []T, limit, more int) ([]T, int) {
	if limit > 0 && len(rows) > limit {
		return rows[:limit], more + len(rows) - limit
	}
	return rows, more
}

// packageEdge is one file-level imports or references row seen from a package-level walk.
type packageEdge struct {
	srcFile, srcPkg, dst int64
	kind                 graph.EdgeKind
	tier                 graph.Tier
	file                 string
	line                 int
	isTest               bool
	state                string
	dstKind              graph.NodeKind
	dstOrigin            graph.Origin
}

const packageEdgeSelect = `SELECT e.src, COALESCE(f.pkg, 0), e.dst, e.kind, e.tier, f.path, e.line, e.is_test,
	COALESCE(fl.state, ''), d.kind, d.origin
	FROM edges e JOIN nodes f ON f.id = e.src LEFT JOIN files fl ON fl.node = f.id JOIN nodes d ON d.id = e.dst
	WHERE f.kind = 'file' AND e.kind IN ('imports', 'references') AND `

func (idx *Index) packageEdges(ctx context.Context, id int64, reverse bool) ([]packageEdge, error) {
	clause := "e.src IN (SELECT id FROM nodes WHERE id = ?1 OR (pkg = ?1 AND kind = 'file'))"
	if reverse {
		clause = "e.dst = ?1"
	}
	var edges []packageEdge
	err := queryRows(ctx, idx.db, packageEdgeSelect+clause, []any{id}, func(rows *sql.Rows) error {
		var e packageEdge
		err := rows.Scan(&e.srcFile, &e.srcPkg, &e.dst, &e.kind, &e.tier, &e.file, &e.line, &e.isTest, &e.state,
			&e.dstKind, &e.dstOrigin)
		edges = append(edges, e)
		return err
	})
	return edges, err
}

// opPackages answers dependents and dependencies: imports roll up to packages, Markdown references stay files.
func (idx *Index) opPackages(ctx context.Context, q graph.Query, res *graph.Result) error {
	starts, unresolved := idx.resolveTargets(ctx, q.Targets, q.Tests)
	res.Unresolved = unresolved
	if len(q.Targets) == 0 {
		var err error
		if starts, err = idx.nodesWhere(ctx, "WHERE n.kind = 'package' AND n.origin = 'local'"); err != nil {
			return err
		}
	}
	reverse := q.Op == graph.OpDependents
	walk := packageWalk{idx: idx, q: q, reverse: reverse, seen: make(map[int64]bool), scope: make(map[int64]bool)}
	var frontier []int64
	for _, row := range starts {
		frontier = walk.start(frontier, row.id)
		// A file or symbol target also stands for its package when looking for importers.
		if reverse && row.pkgID != 0 {
			frontier = walk.start(frontier, row.pkgID)
		}
	}
	if err := walk.run(ctx, frontier); err != nil {
		return err
	}
	if err := idx.buildHits(ctx, walk.hits, q, res); err != nil {
		return err
	}
	return idx.scopedPkgEdges(ctx, q, walk.scope, reverse, res)
}

type packageWalk struct {
	idx     *Index
	q       graph.Query
	reverse bool
	seen    map[int64]bool
	scope   map[int64]bool
	hits    []rawHit
}

func (w *packageWalk) start(frontier []int64, id int64) []int64 {
	if w.seen[id] {
		return frontier
	}
	w.seen[id] = true
	return append(frontier, id)
}

func (w *packageWalk) run(ctx context.Context, frontier []int64) error {
	for depth := 1; depth <= walkDepth(w.q.Depth) && len(frontier) > 0; depth++ {
		var next []int64
		for _, id := range frontier {
			w.scope[id] = true
			edges, err := w.idx.packageEdges(ctx, id, w.reverse)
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

// visit records one hit and returns the frontier extended by packages worth walking further.
func (w *packageWalk) visit(next []int64, from int64, depth int, e packageEdge) []int64 {
	if (e.isTest && !w.q.Tests) || e.state == stateExcluded {
		return next
	}
	target, onward := e.dst, e.dstKind == graph.NodePackage && e.dstOrigin == graph.OriginLocal
	if w.reverse {
		target, onward = e.srcFile, false
		if e.kind == graph.EdgeImports {
			target, onward = e.srcPkg, true
		}
	} else if e.kind == graph.EdgeImports && e.dstOrigin != graph.OriginLocal && !w.q.External {
		return next
	}
	if target == 0 || w.seen[target] {
		return next
	}
	w.seen[target] = true
	w.hits = append(w.hits, rawHit{id: target, from: from, depth: depth, via: e.kind, basis: basisOf(e.kind),
		tier: e.tier, site: site(e.file, e.line)})
	if onward {
		next = append(next, target)
	}
	return next
}

// scopedPkgEdges keeps roll-up rows that leave (dependencies) or enter (dependents) a walked package; never limited.
func (idx *Index) scopedPkgEdges(ctx context.Context, q graph.Query, scope map[int64]bool, reverse bool,
	res *graph.Result) error {
	ids := make([]int64, 0, len(scope))
	for id := range scope {
		ids = append(ids, id)
	}
	nodes, err := idx.nodesByID(ctx, ids)
	if err != nil {
		return err
	}
	keys := make(map[graph.NodeID]bool, len(nodes))
	for _, row := range nodes {
		keys[row.node.ID] = true
	}
	edges, err := idx.pkgEdges(ctx, q.Tests, q.External)
	if err != nil {
		return err
	}
	files, err := idx.fileCount(ctx)
	if err != nil {
		return err
	}
	for _, edge := range edges {
		side := edge.From
		if reverse {
			side = edge.To
		}
		// A never-synced index has no node rows to scope by, so the scanned edges are matched to the targets directly.
		unsynced := files == 0 && (len(q.Targets) == 0 || layers.MatchesTarget(q.Targets, side.Value()))
		if keys[side] || unsynced {
			res.PkgEdges = append(res.PkgEdges, edge)
		}
	}
	return nil
}
