package codegraph

import (
	"context"
	"database/sql"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/tools/codegraph/layers"
)

const nearestCount = 3

// Resolve turns a node id, path, package directory, import path, qualified name or bare symbol name into a node.
func (idx *Index) Resolve(ctx context.Context, _ string, ref string) (graph.Node, bool) {
	rows := idx.resolveAll(ctx, ref)
	if len(rows) == 0 {
		return graph.Node{}, false
	}
	return rows[0].node, true
}

// resolveEach matches exact node ids in batched queries and sends only the rest through the full lookup.
func (idx *Index) resolveEach(ctx context.Context, refs []string) ([]bool, error) {
	known := make(map[string]bool, len(refs))
	for chunk := range slices.Chunk(refs, idBatch) {
		args := make([]any, len(chunk))
		for i, ref := range chunk {
			args[i] = ref
		}
		marks := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		err := queryRows(ctx, idx.db, "SELECT key FROM nodes WHERE key IN ("+marks+")", args, func(rows *sql.Rows) error {
			var key string
			err := rows.Scan(&key)
			known[key] = true
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	found := make([]bool, len(refs))
	for i, ref := range refs {
		if found[i] = known[ref]; !found[i] {
			_, found[i] = idx.Resolve(ctx, idx.root, ref)
		}
	}
	return found, ctx.Err()
}

// resolveAll returns the exact match for an id-like reference, else every symbol with that name, best first.
func (idx *Index) resolveAll(ctx context.Context, ref string) []nodeRow {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil
	}
	if row, ok := idx.resolveKey(ctx, ref); ok {
		return []nodeRow{row}
	}
	return idx.symbolsNamed(ctx, ref)
}

func (idx *Index) resolveKey(ctx context.Context, ref string) (nodeRow, bool) {
	for _, key := range candidateKeys(ref, idx.module) {
		if row, ok := idx.nodeByKey(ctx, key); ok {
			return row, true
		}
	}
	return nodeRow{}, false
}

// candidateKeys lists the node ids a reference could spell, most specific first.
func candidateKeys(ref, module string) []string {
	if graph.NodeID(ref).IsValid() {
		return []string{ref}
	}
	clean := path.Clean(strings.TrimPrefix(ref, "./"))
	keys := []string{"file:" + clean, "pkg:" + clean}
	if module != "" && (clean == module || strings.HasPrefix(clean, module+"/")) {
		local := strings.TrimPrefix(strings.TrimPrefix(clean, module), "/")
		if local == "" {
			local = "."
		}
		keys = append(keys, "pkg:"+local, "sym:"+local)
	}
	return append(keys, "sym:"+clean, "ext:"+clean)
}

// symbolsNamed matches Name, Recv.Name or pkgname.Name; headings never answer a bare code name.
func (idx *Index) symbolsNamed(ctx context.Context, ref string) []nodeRow {
	qualifier, name := "", ref
	if before, after, ok := strings.CutLast(ref, "."); ok {
		qualifier, name = before, after
	}
	if name == "" || strings.Contains(qualifier, "/") {
		return nil
	}
	rows, err := idx.nodesWhere(ctx, `WHERE n.kind = 'symbol' AND n.sym_kind <> 'heading' AND n.name = ?1
		AND (?2 = '' OR n.recv = ?2 OR p.name = ?2)
		ORDER BY n.is_test, n.exported DESC, n.key`, name, qualifier)
	if err != nil {
		return nil
	}
	return rows
}

// resolveTargets resolves each target, expanding globs and directory prefixes; misses come back with nearest ids.
func (idx *Index) resolveTargets(ctx context.Context, targets []string, includeTests bool) ([]nodeRow, []string) {
	var result []nodeRow
	var unresolved []string
	seen := make(map[int64]bool)
	for _, target := range targets {
		rows := idx.expandTarget(ctx, target)
		if kept := withoutTests(rows, includeTests); len(kept) > 0 {
			rows = kept
		}
		if len(rows) == 0 {
			unresolved = append(unresolved, idx.unresolvedNote(ctx, target))
			continue
		}
		for _, row := range rows {
			if !seen[row.id] {
				seen[row.id] = true
				result = append(result, row)
			}
		}
	}
	return result, unresolved
}

func withoutTests(rows []nodeRow, includeTests bool) []nodeRow {
	if includeTests {
		return rows
	}
	var kept []nodeRow
	for _, row := range rows {
		if !row.node.IsTest {
			kept = append(kept, row)
		}
	}
	return kept
}

func hasGlob(s string) bool { return strings.ContainsAny(s, "*?[") }

// expandTarget tries an exact id, then a directory prefix (internal, cmd), then symbol names.
func (idx *Index) expandTarget(ctx context.Context, target string) []nodeRow {
	target = strings.TrimSpace(target)
	if target == "" {
		return nil
	}
	if hasGlob(target) {
		return idx.globNodes(ctx, target)
	}
	if row, ok := idx.resolveKey(ctx, target); ok {
		return []nodeRow{row}
	}
	prefix := path.Clean(strings.TrimPrefix(target, "./")) + "/"
	rows, err := idx.nodesWhere(ctx, `WHERE n.kind = 'package' AND n.origin = 'local'
		AND substr(n.path, 1, length(?1)) = ?1 ORDER BY n.key`, prefix)
	if err == nil && len(rows) > 0 {
		return rows
	}
	return idx.symbolsNamed(ctx, target)
}

// globNodes matches a glob against local package directories and file paths.
func (idx *Index) globNodes(ctx context.Context, pattern string) []nodeRow {
	rows, err := idx.nodesWhere(ctx, `WHERE (n.kind = 'file' OR (n.kind = 'package' AND n.origin = 'local'))
		ORDER BY n.key`)
	if err != nil {
		return nil
	}
	var matched []nodeRow
	for _, row := range rows {
		if layers.MatchGlob(pattern, row.node.Path) {
			matched = append(matched, row)
		}
	}
	return matched
}

func (idx *Index) unresolvedNote(ctx context.Context, target string) string {
	near := idx.nearest(ctx, target)
	if len(near) == 0 {
		return target
	}
	return fmt.Sprintf("%s (nearest: %s)", target, strings.Join(near, ", "))
}

// nearest suggests up to three indexed ids by substring match, then edit distance on the id or its last segment.
func (idx *Index) nearest(ctx context.Context, ref string) []string {
	needle := strings.ToLower(ref)
	if id := graph.NodeID(ref); id.IsValid() {
		needle = strings.ToLower(id.Value())
	}
	limit := max(3, len(needle)/2)
	type scored struct {
		key   string
		score int
	}
	var best []scored
	err := queryRows(ctx, idx.db, `SELECT key FROM nodes WHERE kind <> 'module' AND origin IN ('', 'local')
		AND sym_kind <> 'heading'`, nil, func(rows *sql.Rows) error {
		var key string
		if err := rows.Scan(&key); err != nil {
			return err
		}
		if score := nearScore(needle, strings.ToLower(graph.NodeID(key).Value()), limit); score <= limit {
			best = append(best, scored{key, score})
		}
		return nil
	})
	if err != nil {
		return nil
	}
	slices.SortFunc(best, func(a, b scored) int {
		if a.score != b.score {
			return a.score - b.score
		}
		if len(a.key) != len(b.key) {
			return len(a.key) - len(b.key)
		}
		return strings.Compare(a.key, b.key)
	})
	var keys []string
	for _, s := range best[:min(nearestCount, len(best))] {
		keys = append(keys, s.key)
	}
	return keys
}

func nearScore(needle, value string, limit int) int {
	tail := value[strings.LastIndexAny(value, "/.")+1:]
	score := min(editDistance(needle, tail, limit), editDistance(needle, value, limit))
	if strings.Contains(value, needle) {
		score = min(score, 1)
	}
	return score
}

// editDistance is Levenshtein distance, cut short at limit+1 when the lengths alone already exceed limit.
func editDistance(a, b string, limit int) int {
	if d := len(a) - len(b); d > limit || -d > limit {
		return limit + 1
	}
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}
