// Package extract produces graph facts without owning persistence or layer policy.
package extract

import (
	"bytes"
	"context"
	"path"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
)

type Extractor interface {
	Lang() graph.Lang
	Supports(rel string) bool
	Extract(ctx context.Context, root, rel, module string, src []byte) (FileFacts, error)
}

// SymbolExtractor is an Extractor that can list a file's symbols without the edges and quality findings.
type SymbolExtractor interface {
	Extractor
	Symbols(ctx context.Context, rel, module string, src []byte) []graph.Node
}

type BlankImport struct {
	FromPkg string
	ToPkg   string
	File    string
	Line    int
	IsTest  bool
}

type FileFacts struct {
	File         graph.Node
	Pkg          *graph.Node
	Symbols      []graph.Node
	Edges        []graph.Edge
	ExtPackages  []graph.Node
	BlankImports []BlankImport
	Quality      []graph.QualityFinding
	DroppedCalls int
	Unparsed     bool
}

type ImportScan struct {
	Module       string
	Packages     []graph.Node
	ExtPackages  []graph.Node
	Files        []graph.Node
	Imports      []graph.Edge
	PkgEdges     []graph.PkgEdge
	Symbols      []graph.Node
	BlankImports []BlankImport
	Quality      []graph.QualityFinding
	Complete     bool
}

func newFacts(rel string, src []byte, lang graph.Lang, module string) FileFacts {
	dir := path.Dir(rel)
	pkg := graph.Node{ID: graph.NodeID("pkg:" + dir), Kind: graph.NodePackage,
		Name: path.Base(dir), Path: dir, Lang: lang, Origin: graph.OriginLocal}
	if module != "" {
		pkg.ImportPath = module
		if dir != "." {
			pkg.ImportPath += "/" + dir
		}
	}
	return FileFacts{Pkg: &pkg, File: graph.Node{ID: graph.NodeID("file:" + rel),
		Kind: graph.NodeFile, Name: path.Base(rel), Lang: lang, Pkg: pkg.ID, Path: rel,
		Lines: sourceLines(src), IsTest: strings.HasSuffix(rel, "_test.go")}}
}

func sourceLines(src []byte) int {
	if len(src) == 0 {
		return 0
	}
	n := bytes.Count(src, []byte("\n"))
	if src[len(src)-1] != '\n' {
		n++
	}
	return n
}

func factEdge(f *FileFacts, from, to graph.NodeID, kind graph.EdgeKind, line int) graph.Edge {
	return graph.Edge{From: from, To: to, Kind: kind, Tier: graph.TierExtracted,
		File: f.File.Path, Line: line, Count: 1, IsTest: f.File.IsTest}
}

func addSymbol(f *FileFacts, name, recv string, kind graph.SymbolKind, start, end int) graph.Node {
	key := name
	if recv != "" {
		key = recv + "." + name
	}
	if name == "init" && recv == "" {
		key += "#" + path.Base(f.File.Path)
	}
	n := graph.Node{ID: graph.NodeID("sym:" + f.Pkg.Path + "." + key),
		Kind: graph.NodeSymbol, Name: name, Lang: f.File.Lang, Pkg: f.File.Pkg,
		File: f.File.Path, SymKind: kind, Recv: recv, Line: start, EndLine: end,
		Generated: f.File.Generated, IsTest: f.File.IsTest}
	if f.Pkg.ImportPath != "" {
		n.FQN = f.Pkg.ImportPath + "." + key
	}
	f.Symbols = append(f.Symbols, n)
	f.Edges = append(f.Edges, factEdge(f, f.File.ID, n.ID, graph.EdgeDeclares, start))
	if recv != "" {
		owner := graph.NodeID("sym:" + f.Pkg.Path + "." + recv)
		f.Edges = append(f.Edges, factEdge(f, owner, n.ID, graph.EdgeDeclares, start))
	}
	return n
}

func externalPackage(imp string, lang graph.Lang, origin graph.Origin) graph.Node {
	return graph.Node{ID: graph.NodeID("ext:" + imp), Kind: graph.NodePackage,
		Name: path.Base(imp), Path: imp, ImportPath: imp, Lang: lang, Origin: origin}
}

func sortedNodes(nodes []graph.Node) []graph.Node {
	slices.SortFunc(nodes, func(a, b graph.Node) int { return strings.Compare(string(a.ID), string(b.ID)) })
	return slices.CompactFunc(nodes, func(a, b graph.Node) bool { return a.ID == b.ID })
}

func sortedEdges(edges []graph.Edge) []graph.Edge {
	slices.SortFunc(edges, compareEdges)
	return slices.CompactFunc(edges, func(a, b graph.Edge) bool { return compareEdges(a, b) == 0 })
}

func coalescedEdges(edges []graph.Edge) []graph.Edge {
	slices.SortFunc(edges, compareEdges)
	var result []graph.Edge
	for _, edge := range edges {
		edge.Count = max(1, edge.Count)
		last := len(result) - 1
		if last >= 0 && compareEdges(result[last], edge) == 0 {
			result[last].Count += edge.Count
		} else {
			result = append(result, edge)
		}
	}
	return result
}

func compareEdges(a, b graph.Edge) int {
	left := []string{string(a.From), string(a.To), string(a.Kind), string(a.Tier), a.File, a.Via}
	right := []string{string(b.From), string(b.To), string(b.Kind), string(b.Tier), b.File, b.Via}
	for i := range left {
		if c := strings.Compare(left[i], right[i]); c != 0 {
			return c
		}
	}
	if a.Line != b.Line {
		return a.Line - b.Line
	}
	if a.IsTest == b.IsTest {
		return 0
	}
	if a.IsTest {
		return 1
	}
	return -1
}
