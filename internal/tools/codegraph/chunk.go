package codegraph

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
)

// declSpan is one top-level declaration range with the symbols declared inside it.
type declSpan struct {
	span    graph.Span
	symbols []graph.NodeID
}

// opChunks packs each part's declarations into reading-order chunks from stored line ranges; nothing is re-parsed.
func (idx *Index) opChunks(ctx context.Context, q graph.Query, res *graph.Result) error {
	if q.By == "" {
		// Level waves put a package after everything it imports, which is the reading order chunks promise.
		q.By = graph.SplitLevel
	}
	s, split, unresolved, err := idx.buildSplit(ctx, q)
	if err != nil {
		return err
	}
	res.Unresolved = unresolved
	position := make(map[string]int)
	for _, component := range stronglyConnected(s.proj) {
		for _, dir := range component {
			position[dir] = len(position)
		}
	}
	var chunks []graph.Chunk
	for _, part := range split.Parts {
		dirs := make([]string, 0, len(part.Packages))
		for _, id := range part.Packages {
			dirs = append(dirs, id.Value())
		}
		// stronglyConnected emits dependencies first, so its order is the reading order inside a part.
		slices.SortFunc(dirs, func(a, b string) int { return position[a] - position[b] })
		c := &chunker{part: part.ID, target: q.TargetLines}
		for _, dir := range dirs {
			if err := idx.chunkPackage(ctx, c, s.files[dir], q.Tests); err != nil {
				return err
			}
		}
		c.flush()
		chunks = append(chunks, c.chunks...)
	}
	res.Chunks, res.More = limitRows(chunks, q.Limit, res.More)
	return nil
}

func (idx *Index) chunkPackage(ctx context.Context, c *chunker, files []fileRow, tests bool) error {
	active := make([]fileRow, 0, len(files))
	for _, file := range files {
		// A host-excluded Go file may hold no symbol rows of its own, so it has no declaration spans to cut at.
		if (file.isTest && !tests) || file.state == stateExcluded {
			continue
		}
		active = append(active, file)
	}
	if len(active) == 0 {
		return nil
	}
	spansByFile, err := idx.packageSpans(ctx, active)
	if err != nil {
		return err
	}
	importsByFile, err := idx.packageImports(ctx, active)
	if err != nil {
		return err
	}
	for _, file := range active {
		imports := importsByFile[file.id]
		for _, span := range finalizeFileSpans(file, spansByFile[file.id]) {
			c.add(file, imports, span)
		}
	}
	return nil
}

func sqlIntPlaceholders(files []fileRow) (string, []any) {
	args := make([]any, len(files))
	for i, f := range files {
		args[i] = f.id
	}
	return strings.TrimSuffix(strings.Repeat("?,", len(files)), ","), args
}

const sqlBatchFiles = 500

// packageSpans loads and merges nested symbol declaration ranges for every file in files.
func (idx *Index) packageSpans(ctx context.Context, files []fileRow) (map[int64][]declSpan, error) {
	byID := make(map[int64]string, len(files))
	for _, f := range files {
		byID[f.id] = f.path
	}
	out := make(map[int64][]declSpan, len(files))
	for batch := range slices.Chunk(files, sqlBatchFiles) {
		if err := idx.packageSpansBatch(ctx, batch, byID, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (idx *Index) packageSpansBatch(
	ctx context.Context, batch []fileRow, byID map[int64]string, out map[int64][]declSpan,
) error {
	inClause, args := sqlIntPlaceholders(batch)
	q := `SELECT file, key, line, end_line FROM nodes
		WHERE file IN (` + inClause + `) AND kind = 'symbol' ORDER BY file, line, end_line DESC, key`
	return queryRows(ctx, idx.db, q, args, func(rows *sql.Rows) error {
		var fileID int64
		var key graph.NodeID
		var start, end int
		if err := rows.Scan(&fileID, &key, &start, &end); err != nil {
			return err
		}
		spans := out[fileID]
		if last := len(spans) - 1; last >= 0 && start <= spans[last].span.EndLine {
			spans[last].span.EndLine = max(spans[last].span.EndLine, end)
			spans[last].symbols = append(spans[last].symbols, key)
			out[fileID] = spans
			return nil
		}
		out[fileID] = append(spans, declSpan{
			span:    graph.Span{Path: byID[fileID], StartLine: start, EndLine: max(start, end)},
			symbols: []graph.NodeID{key},
		})
		return nil
	})
}

func finalizeFileSpans(file fileRow, spans []declSpan) []declSpan {
	if (file.lang == graph.LangGo || file.lang == graph.LangPython || file.lang == graph.LangTypeScript) && len(spans) > 0 {
		return spans
	}
	if file.lines == 0 {
		return nil
	}
	// Go, Python and TypeScript symbols carry declaration ranges worth cutting at; other files stay whole.
	whole := declSpan{span: graph.Span{Path: file.path, StartLine: 1, EndLine: file.lines}}
	for _, span := range spans {
		whole.symbols = append(whole.symbols, span.symbols...)
	}
	return []declSpan{whole}
}

func (idx *Index) packageImports(ctx context.Context, files []fileRow) (map[int64][]string, error) {
	out := make(map[int64][]string, len(files))
	for batch := range slices.Chunk(files, sqlBatchFiles) {
		inClause, args := sqlIntPlaceholders(batch)
		q := `SELECT e.src, d.key FROM edges e JOIN nodes d ON d.id = e.dst
			WHERE e.src IN (` + inClause + `) AND e.kind = 'imports' ORDER BY e.src, d.key`
		err := queryRows(ctx, idx.db, q, args, func(rows *sql.Rows) error {
			var fileID int64
			var key graph.NodeID
			if err := rows.Scan(&fileID, &key); err != nil {
				return err
			}
			out[fileID] = append(out[fileID], key.Value())
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	for id, imps := range out {
		out[id] = slices.Compact(imps)
	}
	return out, nil
}

// chunker fills one chunk until the next declaration would pass the target; a declaration is never cut.
type chunker struct {
	part   graph.PartID
	target int
	chunks []graph.Chunk
	cur    *graph.Chunk
}

func (c *chunker) add(file fileRow, imports []string, decl declSpan) {
	lines := decl.span.EndLine - decl.span.StartLine + 1
	if c.cur != nil && c.cur.Lines > 0 && c.cur.Lines+lines > c.target {
		c.flush()
	}
	if c.cur == nil {
		order := len(c.chunks) + 1
		c.cur = &graph.Chunk{ID: graph.ChunkID(fmt.Sprintf("%s.c%d", c.part, order)), Part: c.part, Order: order}
	}
	c.cur.Spans = append(c.cur.Spans, decl.span)
	c.cur.Lines += lines
	c.cur.Oversize = c.cur.Oversize || lines > c.target
	last := len(c.cur.Files) - 1
	if last < 0 || c.cur.Files[last].Path != file.path {
		c.cur.Files = append(c.cur.Files, graph.FileMeta{Path: file.path, Lang: file.lang, Hash: file.hash, Imports: imports})
		last++
	}
	c.cur.Files[last].Symbols = append(c.cur.Files[last].Symbols, decl.symbols...)
	if lines > c.target {
		c.flush()
	}
}

func (c *chunker) flush() {
	if c.cur != nil {
		c.chunks = append(c.chunks, *c.cur)
		c.cur = nil
	}
}
