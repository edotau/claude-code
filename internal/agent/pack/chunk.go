package pack

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

type declSegment struct {
	span FileSpan
	meta FileMetadata
}

// chunkPartition orders files post-order (deepest dirs first, EGM read order) and packs declaration-safe chunks.
func chunkPartition(absRoot, partID string, files []discFile, targetLines int) []CodeChunk {
	ordered := orderFilesPostOrder(files)
	var segs []declSegment
	for _, f := range ordered {
		segs = append(segs, segmentFile(absRoot, f)...)
	}
	return packSegments(partID, segs, targetLines)
}

func orderFilesPostOrder(files []discFile) []discFile {
	byDir := map[string][]discFile{}
	var dirs []string
	for _, f := range files {
		if _, ok := byDir[f.dir]; !ok {
			dirs = append(dirs, f.dir)
		}
		byDir[f.dir] = append(byDir[f.dir], f)
	}
	slices.SortFunc(dirs, func(a, b string) int {
		da, db := dirDepth(a), dirDepth(b)
		if da != db {
			return db - da // deepest leaves first
		}
		return strings.Compare(a, b)
	})
	var out []discFile
	for _, d := range dirs {
		df := byDir[d]
		slices.SortFunc(df, func(a, b discFile) int {
			pa, pb := fileReadPriority(a), fileReadPriority(b)
			if pa != pb {
				return pa - pb
			}
			return strings.Compare(a.rel, b.rel)
		})
		out = append(out, df...)
	}
	return out
}

func dirDepth(d string) int {
	if d == "." || d == "" {
		return 0
	}
	return strings.Count(d, "/") + 1
}

// fileReadPriority orders files: (1) contracts/manifests, (2) entry points, (3) source, (4) configs.
func fileReadPriority(f discFile) int {
	base := strings.ToLower(path.Base(f.rel))
	ext := strings.ToLower(path.Ext(base))
	if isContractOrManifest(base, ext) {
		return 1
	}
	if isEntryPoint(base, f.dir) {
		return 2
	}
	if f.isCode {
		return 3
	}
	return 4
}

func isContractOrManifest(base, ext string) bool {
	switch ext {
	case ".h", ".hh", ".hpp", ".proto", ".graphql", ".gql", ".thrift", ".prisma", ".sql":
		return true
	}
	switch base {
	case "go.mod", "package.json", "cargo.toml", "pyproject.toml", "makefile", "build", "build.bazel":
		return true
	}
	return strings.HasSuffix(base, ".schema.json")
}

func isEntryPoint(base, dir string) bool {
	stem := strings.TrimSuffix(base, path.Ext(base))
	switch stem {
	case "main", "index", "lib", "mod", "__init__":
		return true
	}
	return dir != "." && stem == strings.ToLower(path.Base(dir))
}

func isConfigFile(base, ext string) bool {
	switch ext {
	case ".yaml", ".yml", ".toml", ".ini", ".cfg", ".conf", ".tmpl":
		return true
	case ".json":
		return !isContractOrManifest(base, ext)
	}
	return false
}

func isSourceOrContract(base, ext string) bool {
	if isContractOrManifest(base, ext) {
		return true
	}
	switch ext {
	case ".go", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".py", ".rs", ".java", ".kt", ".c", ".cc", ".cpp", ".cs", ".rb", ".sh", ".zsh":
		return true
	}
	return false
}

func segmentFile(absRoot string, f discFile) []declSegment {
	abs := filepath.Join(absRoot, filepath.FromSlash(f.rel))
	b, err := os.ReadFile(abs)
	if err != nil {
		return nil
	}
	lines := max(countLines(b), 1)
	sum := sha256.Sum256(b)
	meta := FileMetadata{Path: f.rel, Language: fileLanguage(f.rel), SHA256: hex.EncodeToString(sum[:16])}
	if strings.HasSuffix(f.rel, ".go") {
		if segs := segmentGoFile(f.rel, b, meta, lines); len(segs) > 0 {
			return segs
		}
	}
	return []declSegment{{span: FileSpan{Path: f.rel, StartLine: 1, EndLine: lines}, meta: meta}}
}

// segmentGoFile splits a Go source file strictly on top-level ast.Decl boundaries, preserving imports and symbols.
func segmentGoFile(rel string, src []byte, meta FileMetadata, totalLines int) []declSegment {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, rel, src, parser.ParseComments)
	if err != nil {
		return nil
	}
	meta.Imports, meta.Symbols = extractGoMeta(fset, file)
	if len(file.Decls) == 0 {
		return []declSegment{{span: FileSpan{Path: rel, StartLine: 1, EndLine: totalLines}, meta: meta}}
	}
	var segs []declSegment
	cursor := 1
	for i, decl := range file.Decls {
		end := fset.PositionFor(decl.End(), false).Line
		if i == len(file.Decls)-1 && end < totalLines {
			end = totalLines
		}
		if end < cursor {
			continue
		}
		segs = append(segs, declSegment{span: FileSpan{Path: rel, StartLine: cursor, EndLine: end}, meta: meta})
		cursor = end + 1
	}
	return segs
}

func extractGoMeta(fset *token.FileSet, file *ast.File) ([]ImportRef, []SymbolRef) {
	var imps []ImportRef
	for _, imp := range file.Imports {
		ref := ImportRef{Path: strings.Trim(imp.Path.Value, `"`)}
		if imp.Name != nil {
			ref.Alias = imp.Name.Name
		}
		imps = append(imps, ref)
	}
	var syms []SymbolRef
	for _, decl := range file.Decls {
		syms = append(syms, declSymbols(fset, decl)...)
	}
	return imps, syms
}

func declSymbols(fset *token.FileSet, decl ast.Decl) []SymbolRef {
	start := fset.PositionFor(decl.Pos(), false).Line
	end := fset.PositionFor(decl.End(), false).Line
	switch d := decl.(type) {
	case *ast.FuncDecl:
		return []SymbolRef{{
			Name: d.Name.Name, Kind: "func", Receiver: goRecvName(d.Recv),
			Exported: ast.IsExported(d.Name.Name), StartLine: start, EndLine: end,
		}}
	case *ast.GenDecl:
		var out []SymbolRef
		for _, spec := range d.Specs {
			out = append(out, genSpecSymbols(fset, d.Tok.String(), spec)...)
		}
		return out
	}
	return nil
}

func genSpecSymbols(fset *token.FileSet, kind string, spec ast.Spec) []SymbolRef {
	start := fset.PositionFor(spec.Pos(), false).Line
	end := fset.PositionFor(spec.End(), false).Line
	switch s := spec.(type) {
	case *ast.TypeSpec:
		return []SymbolRef{{Name: s.Name.Name, Kind: "type", Exported: ast.IsExported(s.Name.Name), StartLine: start, EndLine: end}}
	case *ast.ValueSpec:
		var out []SymbolRef
		for _, n := range s.Names {
			out = append(out, SymbolRef{Name: n.Name, Kind: kind, Exported: ast.IsExported(n.Name), StartLine: start, EndLine: end})
		}
		return out
	}
	return nil
}

func goRecvName(fl *ast.FieldList) string {
	if fl == nil || len(fl.List) == 0 {
		return ""
	}
	expr := fl.List[0].Type
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	if id, ok := expr.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

// packSegments greedily packs indivisible declaration segments up to targetLines without splitting mid-body.
func packSegments(partID string, segs []declSegment, targetLines int) []CodeChunk {
	if len(segs) == 0 {
		return nil
	}
	var out []CodeChunk
	var cur []declSegment
	curLines := 0
	flush := func() {
		if len(cur) == 0 {
			return
		}
		out = append(out, buildCodeChunk(partID, len(out)+1, cur, curLines, targetLines))
		cur, curLines = nil, 0
	}
	for _, s := range segs {
		n := s.span.EndLine - s.span.StartLine + 1
		if curLines > 0 && curLines+n > targetLines {
			flush()
		}
		cur = append(cur, s)
		curLines += n
		if curLines >= targetLines {
			flush()
		}
	}
	flush()
	return out
}

func buildCodeChunk(partID string, order int, segs []declSegment, lines, target int) CodeChunk {
	var spans []FileSpan
	var files []FileMetadata
	seen := map[string]bool{}
	for _, s := range segs {
		if n := len(spans); n > 0 && spans[n-1].Path == s.span.Path && spans[n-1].EndLine+1 == s.span.StartLine {
			spans[n-1].EndLine = s.span.EndLine
		} else {
			spans = append(spans, s.span)
		}
		if !seen[s.meta.Path] {
			seen[s.meta.Path] = true
			files = append(files, s.meta)
		}
	}
	return CodeChunk{
		ID: fmt.Sprintf("%s-c%d", partID, order), Order: order, Lines: lines,
		Oversize: lines > target, Spans: spans, Files: files,
	}
}

func fileLanguage(rel string) string {
	return strings.TrimPrefix(strings.ToLower(path.Ext(rel)), ".")
}

func countLines(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	n := bytes.Count(b, []byte{'\n'})
	if b[len(b)-1] != '\n' {
		n++
	}
	return n
}

func bytesHasNUL(b []byte) bool {
	return bytes.IndexByte(b[:min(len(b), 8192)], 0) >= 0
}
