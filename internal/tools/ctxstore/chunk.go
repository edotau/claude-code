package ctxstore

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/core/memo"
)

const (
	defaultSoftChunkBytes = 4096
	defaultHardChunkBytes = 12288
)

var extFormatMap = map[string]string{
	".md": "markdown", ".markdown": "markdown", ".mdx": "markdown",
	".go": "go",
	".py": "python", ".pyw": "python",
	".js": "brace", ".mjs": "brace", ".cjs": "brace", ".jsx": "brace",
	".ts": "brace", ".tsx": "brace", ".mts": "brace", ".cts": "brace",
	".java": "brace", ".cs": "brace", ".c": "brace", ".cpp": "brace", ".cc": "brace",
	".h": "brace", ".hpp": "brace", ".rs": "brace", ".php": "brace", ".swift": "brace",
	".kt": "brace", ".kts": "brace", ".scala": "brace", ".css": "brace", ".scss": "brace",
	".rb": "ruby", ".rake": "ruby",
	".sh": "shell", ".bash": "shell", ".zsh": "shell", ".ps1": "shell",
	".sql":  "sql",
	".json": "json", ".jsonc": "json", ".jsonl": "jsonl",
	".yaml": "yaml", ".yml": "yaml",
	".toml": "toml", ".ini": "toml", ".conf": "toml", ".cfg": "toml", ".env": "toml",
	".diff": "diff", ".patch": "diff",
	".log": "log", ".trace": "log", ".out": "log", ".err": "log",
}

// DetectFormat classifies content into a semantic chunking strategy from path extension or header lines.
func DetectFormat(filePath, content string) string {
	if filePath != "" {
		ext := strings.ToLower(filepath.Ext(filePath))
		if fmtName, ok := extFormatMap[ext]; ok {
			return fmtName
		}
		switch strings.ToLower(filepath.Base(filePath)) {
		case "dockerfile", "makefile":
			return "shell"
		case "gemfile", "rakefile":
			return "ruby"
		}
	}
	head := strings.TrimSpace(content[:min(len(content), 1024)])
	switch {
	case strings.HasPrefix(head, "diff --git ") || strings.HasPrefix(head, "--- a/"):
		return "diff"
	case strings.HasPrefix(head, "# ") || strings.HasPrefix(head, "## "):
		return "markdown"
	case looksLikeLogLine(firstLine(head)):
		return "log"
	case strings.HasPrefix(head, "{") || strings.HasPrefix(head, "["):
		return "json"
	}
	return "text"
}

// ChunkContent splits text into semantic format-aware chunks bounded by soft and hard byte caps.
func ChunkContent(text, filePath, kindHint string) []memo.CtxChunk {
	if text == "" {
		return nil
	}
	norm := strings.ReplaceAll(text, "\r\n", "\n")
	format := DetectFormat(filePath, norm)
	if (kindHint == "execution" || kindHint == "batch" || kindHint == "spill") && format == "text" {
		if looksLikeLogSample(norm) {
			format = "log"
		}
	}
	raw := dispatchChunker(format, norm, filePath)
	if len(raw) == 0 {
		raw = []memo.CtxChunk{{
			StartLine: 1,
			EndLine:   strings.Count(norm, "\n") + 1,
			Context:   fallbackLabel(filePath, "content"),
			Kind:      "full",
			Text:      norm,
		}}
	}
	return normalizeChunks(raw, defaultHardChunkBytes)
}

func dispatchChunker(format, text, filePath string) []memo.CtxChunk {
	switch format {
	case "go":
		if chunks := chunkGoAST(text, filePath); len(chunks) > 0 {
			return chunks
		}
		return chunkBrace(text, filePath)
	case "markdown":
		return chunkMarkdown(text, filePath)
	case "python":
		return chunkIndent(text, filePath, "python")
	case "ruby":
		return chunkIndent(text, filePath, "ruby")
	case "brace":
		return chunkBrace(text, filePath)
	case "shell":
		return chunkShell(text, filePath)
	case "sql":
		return chunkSQL(text, filePath)
	case "json":
		return chunkStructured(text, filePath, "json")
	case "jsonl":
		return chunkJSONL(text, filePath)
	case "yaml", "toml":
		return chunkStructured(text, filePath, format)
	case "diff":
		return chunkDiff(text, filePath)
	case "log":
		return chunkLogs(text, filePath)
	default:
		return chunkParagraphs(text, filePath)
	}
}

func normalizeChunks(raw []memo.CtxChunk, hardLimit int) []memo.CtxChunk {
	out := make([]memo.CtxChunk, 0, len(raw))
	for _, c := range raw {
		if strings.TrimSpace(c.Text) == "" {
			continue
		}
		if len(c.Text) <= hardLimit {
			c.Ord = len(out)
			out = append(out, c)
			continue
		}
		for _, sub := range splitOversized(c, hardLimit) {
			sub.Ord = len(out)
			out = append(out, sub)
		}
	}
	return out
}

func splitOversized(chunk memo.CtxChunk, limit int) []memo.CtxChunk {
	lines := strings.Split(chunk.Text, "\n")
	var out []memo.CtxChunk
	var cur []string
	curBytes, startLine, part := 0, max(1, chunk.StartLine), 1
	flush := func() {
		if len(cur) == 0 {
			return
		}
		ctx := chunk.Context
		if part > 1 || len(cur) < len(lines) {
			ctx = fmt.Sprintf("%s [part %d]", chunk.Context, part)
		}
		out = append(out, memo.CtxChunk{
			StartLine: startLine,
			EndLine:   startLine + len(cur) - 1,
			Context:   ctx,
			Kind:      chunk.Kind,
			Text:      strings.Join(cur, "\n"),
		})
		startLine += len(cur)
		cur, curBytes = nil, 0
		part++
	}
	for _, line := range lines {
		for len(line)+1 > limit && limit > utf8.UTFMax {
			flush()
			head := cutUTF8(line, limit-1)
			cur, line = []string{head}, line[len(head):]
			flush()
			startLine-- // the rest is still the same source line
		}
		lb := len(line) + 1
		if curBytes+lb > limit && len(cur) > 0 {
			flush()
		}
		cur = append(cur, line)
		curBytes += lb
	}
	flush()
	return out
}

// chunkGoAST slices Go source along exact AST declarations, attaching doc comments and receiver names.
func chunkGoAST(text, filePath string) []memo.CtxChunk {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filePath, text, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil || len(file.Decls) == 0 {
		return nil
	}
	lines := strings.Split(text, "\n")
	var chunks []memo.CtxChunk
	cursor := 1
	pkgLabel := "package " + file.Name.Name
	for _, decl := range file.Decls {
		start, end, ctxLabel, kind := goDeclRange(fset, decl, pkgLabel)
		if kind == "import" {
			continue
		}
		if end < cursor {
			continue // it shares its line with the previous declaration, whose chunk holds the whole line
		}
		start = max(cursor, min(start, len(lines)))
		end = min(max(start, end), len(lines))
		if start > cursor {
			gap := strings.Join(lines[cursor-1:start-1], "\n")
			if strings.TrimSpace(gap) != "" {
				chunks = append(chunks, memo.CtxChunk{
					StartLine: cursor, EndLine: start - 1, Context: pkgLabel, Kind: "go_preamble", Text: gap,
				})
			}
		}
		chunks = append(chunks, memo.CtxChunk{
			StartLine: start, EndLine: end, Context: ctxLabel, Kind: kind,
			Text: strings.Join(lines[start-1:end], "\n"),
		})
		cursor = end + 1
	}
	if cursor <= len(lines) {
		tail := strings.Join(lines[cursor-1:], "\n")
		if strings.TrimSpace(tail) != "" {
			chunks = append(chunks, memo.CtxChunk{
				StartLine: cursor, EndLine: len(lines), Context: pkgLabel, Kind: "go_tail", Text: tail,
			})
		}
	}
	return chunks
}

func goDeclRange(fset *token.FileSet, decl ast.Decl, pkgLabel string) (start, end int, label, kind string) {
	start = fset.PositionFor(decl.Pos(), false).Line
	end = fset.PositionFor(decl.End()-1, false).Line
	switch d := decl.(type) {
	case *ast.FuncDecl:
		if d.Doc != nil {
			start = min(start, fset.PositionFor(d.Doc.Pos(), false).Line)
		}
		if d.Recv != nil && len(d.Recv.List) > 0 {
			return start, end, fmt.Sprintf("func (%s) %s", exprTypeName(d.Recv.List[0].Type), d.Name.Name), "go_method"
		}
		return start, end, "func " + d.Name.Name, "go_func"
	case *ast.GenDecl:
		if d.Doc != nil {
			start = min(start, fset.PositionFor(d.Doc.Pos(), false).Line)
		}
		if d.Tok == token.IMPORT {
			return start, end, pkgLabel, "import"
		}
		return start, end, goGenDeclLabel(d, pkgLabel), "go_" + strings.ToLower(d.Tok.String())
	default:
		return start, end, pkgLabel, "go_decl"
	}
}

func goGenDeclLabel(d *ast.GenDecl, fallback string) string {
	for _, spec := range d.Specs {
		switch s := spec.(type) {
		case *ast.TypeSpec:
			return "type " + s.Name.Name
		case *ast.ValueSpec:
			if len(s.Names) > 0 {
				return strings.ToLower(d.Tok.String()) + " " + s.Names[0].Name
			}
		}
	}
	return fallback
}

func exprTypeName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.StarExpr:
		return "*" + exprTypeName(e.X)
	case *ast.Ident:
		return e.Name
	case *ast.IndexExpr:
		return exprTypeName(e.X)
	case *ast.IndexListExpr:
		return exprTypeName(e.X)
	default:
		return "recv"
	}
}

type mdHeader struct {
	level int
	title string
}

func formatBreadcrumb(stack []mdHeader, filePath string) string {
	if len(stack) == 0 {
		return fallbackLabel(filePath, "markdown")
	}
	parts := make([]string, len(stack))
	for i, h := range stack {
		parts[i] = strings.Repeat("#", h.level) + " " + h.title
	}
	return strings.Join(parts, " > ")
}

func chunkMarkdown(text, filePath string) []memo.CtxChunk {
	lines := strings.Split(text, "\n")
	var chunks []memo.CtxChunk
	var cur []string
	var stack []mdHeader
	startLine, curBytes, fence := 1, 0, ""
	flush := func(endLine int) {
		if len(cur) == 0 {
			return
		}
		chunks = append(chunks, memo.CtxChunk{
			StartLine: startLine, EndLine: endLine, Context: formatBreadcrumb(stack, filePath),
			Kind: "markdown_section", Text: strings.Join(cur, "\n"),
		})
		cur, curBytes = nil, 0
	}
	for i, line := range lines {
		lineNum := i + 1
		fence = updateFenceState(fence, line)
		if fence == "" {
			if lvl, title, ok := parseMarkdownHeading(line); ok {
				flush(lineNum - 1)
				for len(stack) > 0 && stack[len(stack)-1].level >= lvl {
					stack = stack[:len(stack)-1]
				}
				stack = append(stack, mdHeader{level: lvl, title: title})
				startLine, cur, curBytes = lineNum, []string{line}, len(line)+1
				continue
			}
		}
		if len(cur) == 0 {
			startLine = lineNum
		}
		cur = append(cur, line)
		curBytes += len(line) + 1
		if fence == "" && curBytes > defaultSoftChunkBytes && strings.TrimSpace(line) == "" {
			flush(lineNum)
		}
	}
	flush(len(lines))
	return chunks
}

func updateFenceState(active, line string) string {
	trim := strings.TrimLeft(line, " \t")
	ch := byte(0)
	if strings.HasPrefix(trim, "```") {
		ch = '`'
	} else if strings.HasPrefix(trim, "~~~") {
		ch = '~'
	}
	if ch == 0 {
		return active
	}
	n := 0
	for n < len(trim) && trim[n] == ch {
		n++
	}
	delim := trim[:n]
	if active == "" {
		return delim
	}
	if active[0] == ch && n >= len(active) && strings.TrimSpace(trim[n:]) == "" {
		return ""
	}
	return active
}

func parseMarkdownHeading(line string) (int, string, bool) {
	if len(line) < 2 || line[0] != '#' {
		return 0, "", false
	}
	lvl := 0
	for lvl < len(line) && lvl < 6 && line[lvl] == '#' {
		lvl++
	}
	if lvl >= len(line) || (line[lvl] != ' ' && line[lvl] != '\t') {
		return 0, "", false
	}
	title := strings.TrimSpace(line[lvl:])
	return lvl, title, title != ""
}

func fallbackLabel(filePath, def string) string {
	if strings.TrimSpace(filePath) != "" {
		return filePath
	}
	return def
}

func firstLine(s string) string {
	if before, _, ok := strings.Cut(s, "\n"); ok {
		return before
	}
	return s
}
