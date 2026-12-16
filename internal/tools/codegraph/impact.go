package codegraph

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/codegraph/layers"
)

var hunkHeader = textx.LazyRegexp(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

type lineRange struct{ start, end int }

// opImpact is the blast radius of targets or of a diff: imports, then calls/references/implements, then history.
func (idx *Index) opImpact(ctx context.Context, q graph.Query, res *graph.Result) error {
	var starts []nodeRow
	changed := q.Targets
	var err error
	if q.Diff != "" {
		starts, res.Unresolved, changed, err = idx.diffTargets(ctx, q.Diff)
		if err != nil {
			return err
		}
	} else {
		starts, res.Unresolved = idx.resolveTargets(ctx, q.Targets, q.Tests)
	}
	// A surface also matches a path the index does not hold (an asset, a mod), so the paths as given count too.
	if rules, ok := idx.fileRules(); ok {
		res.Surfaces = layers.SurfacesFor(rules, append(startPaths(starts), changed...))
	}
	walk := &impactWalk{idx: idx, q: q, seen: make(map[int64]bool), tier: make(map[int64]graph.Tier)}
	if err := walk.run(ctx, starts); err != nil {
		return err
	}
	return idx.buildHits(ctx, walk.hits, q, res)
}

// startPaths lists each start's own path and its file's, so a surface matches a package, a file or a symbol in it.
func startPaths(starts []nodeRow) []string {
	var paths []string
	for _, s := range starts {
		for _, p := range []string{s.node.Path, s.node.File} {
			if p != "" && !slices.Contains(paths, p) {
				paths = append(paths, p)
			}
		}
	}
	return paths
}

// impactItem is a frontier entry; pkg is the owning package of a file, whose importers the file's change reaches.
type impactItem struct {
	id, pkg int64
	kind    graph.NodeKind
}

type impactWalk struct {
	idx  *Index
	q    graph.Query
	seen map[int64]bool
	tier map[int64]graph.Tier
	hits []rawHit
}

func (w *impactWalk) allowed(kind graph.EdgeKind) bool {
	return len(w.q.Kinds) == 0 || slices.Contains(w.q.Kinds, kind)
}

func (w *impactWalk) run(ctx context.Context, starts []nodeRow) error {
	var frontier []impactItem
	var files []int64
	for _, row := range starts {
		w.seen[row.id] = true
		frontier = append(frontier, impactItem{id: row.id, pkg: row.pkgID, kind: row.node.Kind})
		switch row.node.Kind {
		case graph.NodeFile:
			files = append(files, row.id)
		case graph.NodeSymbol:
			files = append(files, row.fileID)
		}
	}
	seeded, err := w.seedSymbols(ctx, starts)
	if err != nil {
		return err
	}
	frontier = append(frontier, seeded...)
	for depth := 1; depth <= walkDepth(w.q.Depth) && len(frontier) > 0; depth++ {
		var next []impactItem
		for _, item := range frontier {
			if next, err = w.expand(ctx, next, item, depth); err != nil {
				return err
			}
		}
		frontier = next
	}
	return w.history(ctx, files)
}

// seedSymbols lets a changed file reach the callers of what it declares; the symbols themselves are not hits.
func (w *impactWalk) seedSymbols(ctx context.Context, starts []nodeRow) ([]impactItem, error) {
	var items []impactItem
	for _, row := range starts {
		if row.node.Kind != graph.NodeFile {
			continue
		}
		symbols, err := w.idx.nodesWhere(ctx, "WHERE n.file = ? AND n.kind = 'symbol' AND n.sym_kind <> 'heading'", row.id)
		if err != nil {
			return nil, err
		}
		for _, sym := range symbols {
			if !w.seen[sym.id] {
				w.seen[sym.id] = true
				items = append(items, impactItem{id: sym.id, pkg: sym.pkgID, kind: graph.NodeSymbol})
			}
		}
	}
	return items, nil
}

func (w *impactWalk) expand(ctx context.Context, next []impactItem, item impactItem, depth int) ([]impactItem, error) {
	kinds := []graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences, graph.EdgeImplements}
	target := item.id
	switch item.kind {
	case graph.NodePackage:
		kinds = []graph.EdgeKind{graph.EdgeImports, graph.EdgeReferences}
	case graph.NodeFile:
		var err error
		if next, err = w.follow(ctx, next, item.id, item.id, depth, []graph.EdgeKind{graph.EdgeReferences}); err != nil {
			return next, err
		}
		kinds, target = []graph.EdgeKind{graph.EdgeImports}, item.pkg
	}
	return w.follow(ctx, next, item.id, target, depth, kinds)
}

// follow walks edges into target and credits them to from, so a file's hit names the file, not its package.
func (w *impactWalk) follow(ctx context.Context, next []impactItem, from, target int64, depth int,
	kinds []graph.EdgeKind) ([]impactItem, error) {
	kinds = slices.DeleteFunc(slices.Clone(kinds), func(k graph.EdgeKind) bool { return !w.allowed(k) })
	if target == 0 || len(kinds) == 0 {
		return next, nil
	}
	edges, err := w.idx.edgesAt(ctx, target, true, kinds)
	if err != nil {
		return next, err
	}
	var fresh []int64
	for _, e := range edges {
		semantic := e.kind != graph.EdgeImports
		if w.seen[e.src] || (e.isTest && !w.q.Tests) || (semantic && !e.tier.AtLeast(w.q.MinTier)) {
			continue
		}
		w.seen[e.src] = true
		tier := e.tier
		if prior, ok := w.tier[from]; ok {
			tier = prior.Weaker(e.tier)
		}
		w.tier[e.src] = tier
		w.hits = append(w.hits, rawHit{id: e.src, from: from, depth: depth, via: e.kind, basis: basisOf(e.kind),
			tier: tier, site: site(e.file, e.line)})
		fresh = append(fresh, e.src)
	}
	rows, err := w.idx.nodesByID(ctx, fresh)
	if err != nil {
		return next, err
	}
	for _, id := range fresh {
		next = append(next, impactItem{id: id, pkg: rows[id].pkgID, kind: rows[id].node.Kind})
	}
	return next, nil
}

// history adds co_change partners of the start files: one hop, never continued through another edge.
func (w *impactWalk) history(ctx context.Context, files []int64) error {
	if w.q.NoHistory || !w.allowed(graph.EdgeCoChange) {
		return nil
	}
	for _, file := range files {
		for _, reverse := range []bool{false, true} {
			edges, err := w.idx.edgesAt(ctx, file, reverse, []graph.EdgeKind{graph.EdgeCoChange})
			if err != nil {
				return err
			}
			for _, e := range edges {
				other := e.dst
				if reverse {
					other = e.src
				}
				if w.seen[other] {
					continue
				}
				w.seen[other] = true
				w.hits = append(w.hits, rawHit{id: other, from: file, depth: 1, via: graph.EdgeCoChange,
					basis: graph.BasisHistorical, tier: e.tier})
			}
		}
	}
	return nil
}

// diffTargets maps a revision range to the symbols its hunks touch; a file with no touched symbol stands for itself.
func (idx *Index) diffTargets(ctx context.Context, rev string) (starts []nodeRow, unresolved, names []string, err error) {
	if strings.HasPrefix(rev, "-") {
		return nil, nil, nil, fmt.Errorf("invalid revision range %q", rev)
	}
	names, err = proc.GitNUL(ctx, idx.root, diffArgs("--name-only", "-z", rev, "--")...)
	if err != nil {
		return nil, nil, nil, err
	}
	patch, err := proc.Git(ctx, idx.root, diffArgs("-U0", "--no-color", "--src-prefix=a/", "--dst-prefix=b/", rev, "--")...)
	if err != nil {
		return nil, nil, nil, err
	}
	ranges := hunkRanges(patch)
	for _, name := range names {
		file, ok := idx.nodeByKey(ctx, "file:"+name)
		if !ok {
			unresolved = append(unresolved, name+" (not indexed)")
			continue
		}
		touched, err := idx.touchedSymbols(ctx, file, ranges[name])
		if err != nil {
			return nil, nil, nil, err
		}
		if len(touched) == 0 {
			touched = []nodeRow{file}
		}
		starts = append(starts, touched...)
	}
	return starts, unresolved, names, nil
}

// diffArgs builds a git diff that runs no configured external diff or textconv helper and reports renames as edits.
func diffArgs(args ...string) []string {
	return append([]string{"-c", "diff.external=", "-c", "core.quotePath=false", "diff",
		"--no-ext-diff", "--no-textconv", "--no-renames"}, args...)
}

// hunkRanges reads the new-side line ranges of a zero-context unified diff, keyed by repo-relative path.
func hunkRanges(patch string) map[string][]lineRange {
	ranges := make(map[string][]lineRange)
	current := ""
	for line := range strings.SplitSeq(patch, "\n") {
		if name, ok := strings.CutPrefix(line, "+++ b/"); ok {
			current = strings.TrimSpace(name)
			continue
		}
		match := hunkHeader().FindStringSubmatch(line)
		if match == nil || current == "" {
			continue
		}
		start, _ := strconv.Atoi(match[1])
		count := 1
		if match[2] != "" {
			count, _ = strconv.Atoi(match[2])
		}
		// A pure deletion has count 0 and sits between two lines; widen it so the enclosing symbol is found.
		end := start + max(count, 1) - 1
		if count == 0 {
			end = start + 1
		}
		ranges[current] = append(ranges[current], lineRange{start, end})
	}
	return ranges
}

func (idx *Index) touchedSymbols(ctx context.Context, file nodeRow, ranges []lineRange) ([]nodeRow, error) {
	if len(ranges) == 0 {
		return nil, nil
	}
	symbols, err := idx.nodesWhere(ctx, "WHERE n.file = ? AND n.kind = 'symbol' AND n.sym_kind <> 'heading'", file.id)
	if err != nil {
		return nil, err
	}
	var touched []nodeRow
	for _, sym := range symbols {
		for _, r := range ranges {
			if sym.node.Line <= r.end && sym.node.EndLine >= r.start {
				touched = append(touched, sym)
				break
			}
		}
	}
	return touched, nil
}
