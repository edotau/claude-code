package codegraph

import (
	"context"
	"database/sql"
	"fmt"
	"slices"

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
	for _, file := range files {
		// A host-excluded Go file may hold no symbol rows of its own, so it has no declaration spans to cut at.
		if (file.isTest && !tests) || file.state == stateExcluded {
			continue
		}
		spans, err := idx.fileSpans(ctx, file)
		if err != nil {
			return err
		}
		imports, err := idx.fileImports(ctx, file.id)
		if err != nil {
			return err
		}
		for _, span := range spans {
			c.add(file, imports, span)
		}
	}
	return nil
}

// fileSpans merges nested symbols (interface methods, grouped specs) into their enclosing declaration.
func (idx *Index) fileSpans(ctx context.Context, file fileRow) ([]declSpan, error) {
	var spans []declSpan
	err := queryRows(ctx, idx.db, `SELECT key, line, end_line FROM nodes
		WHERE file = ? AND kind = 'symbol' ORDER BY line, end_line DESC, key`, []any{file.id},
		func(rows *sql.Rows) error {
			var key graph.NodeID
			var start, end int
			if err := rows.Scan(&key, &start, &end); err != nil {
				return err
			}
			if last := len(spans) - 1; last >= 0 && start <= spans[last].span.EndLine {
				spans[last].span.EndLine = max(spans[last].span.EndLine, end)
				spans[last].symbols = append(spans[last].symbols, key)
				return nil
			}
			spans = append(spans, declSpan{span: graph.Span{Path: file.path, StartLine: start, EndLine: max(start, end)},
				symbols: []graph.NodeID{key}})
			return nil
		})
	if err != nil {
		return nil, err
	}
	if (file.lang == graph.LangGo || file.lang == graph.LangPython || file.lang == graph.LangTypeScript) && len(spans) > 0 {
		return spans, nil
	}
	if file.lines == 0 {
		return nil, nil
	}
	// Go, Python and TypeScript symbols carry declaration ranges worth cutting at; other files stay whole.
	whole := declSpan{span: graph.Span{Path: file.path, StartLine: 1, EndLine: file.lines}}
	for _, span := range spans {
		whole.symbols = append(whole.symbols, span.symbols...)
	}
	return []declSpan{whole}, nil
}

func (idx *Index) fileImports(ctx context.Context, fileID int64) ([]string, error) {
	var imports []string
	err := queryRows(ctx, idx.db, `SELECT d.key FROM edges e JOIN nodes d ON d.id = e.dst
		WHERE e.src = ? AND e.kind = 'imports' ORDER BY d.key`, []any{fileID}, func(rows *sql.Rows) error {
		var key graph.NodeID
		if err := rows.Scan(&key); err != nil {
			return err
		}
		imports = append(imports, key.Value())
		return nil
	})
	return slices.Compact(imports), err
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
