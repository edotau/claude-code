package extract

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/parallel"
)

func ScanImports(ctx context.Context, root string, ignore []string, includeTests bool) (ImportScan, error) {
	return ScanImportsWith(ctx, root, ignore, ImportOptions{Tests: includeTests})
}

// ImportOptions lets layer reports omit unused facts without losing syntax errors or build constraints.
type ImportOptions struct {
	Tests       bool
	SkipQuality bool
	NeedSymbols func(dir string) bool
	Cache       ImportCache
}

func ScanImportsWith(ctx context.Context, root string, ignore []string, opts ImportOptions) (ImportScan, error) {
	module, err := ReadModule(root)
	if err != nil {
		return ImportScan{}, err
	}
	files, truncated, err := ListFiles(ctx, root, ignore, 0)
	result := ImportScan{Module: module, Complete: err == nil && !truncated}
	if err != nil {
		return result, err
	}
	nested := nestedModules(files)
	memo := loadMemo(opts.Cache, module)
	var listed []string
	if memo != nil {
		listed = slices.Sorted(slices.Values(files))
	}
	scannable := slices.DeleteFunc(files, func(rel string) bool {
		return !scanGoPath(rel, opts.Tests) || inNestedModule(rel, nested)
	})
	scanned, err := parallel.Map(ctx, scanWorkers, scannable, func(_ context.Context, rel string) (scannedFile, error) {
		return memo.scan(ctx, root, rel, module, opts), nil
	})
	if err != nil {
		result.Complete = false
		return result, err
	}
	memo.save(listed, scanned)
	result.Files = make([]graph.Node, 0, len(scanned))
	result.Packages = make([]graph.Node, 0, len(scanned))
	var failures []error
	growImportScan(&result, scanned)
	for _, f := range scanned {
		if f.err != nil {
			result.Complete = false
			failures = append(failures, f.err)
		}
		if f.included {
			appendImportFacts(&result, f.facts)
		}
	}
	result.Packages = sortedNodes(result.Packages)
	result.ExtPackages = sortedNodes(result.ExtPackages)
	result.Imports = sortedEdges(result.Imports)
	result.PkgEdges = rollupImports(result.Imports)
	return result, errors.Join(failures...)
}

// scanWorkers bounds the parallel file scans of one ScanImports.
const scanWorkers = 8

// scannedFile is one file's scan: a parse failure is kept beside the facts, which may still be included.
type scannedFile struct {
	facts    FileFacts
	included bool
	err      error
	key      string
	entry    *memoEntry
}

// growImportScan sizes the appended slices once; an empty total leaves a slice nil.
func growImportScan(scan *ImportScan, scanned []scannedFile) {
	var external, symbols, edges int
	for _, f := range scanned {
		if f.included {
			external += len(f.facts.ExtPackages)
			symbols += len(f.facts.Symbols)
			edges += len(f.facts.Edges)
		}
	}
	scan.ExtPackages = slices.Grow(scan.ExtPackages, external)
	scan.Symbols = slices.Grow(scan.Symbols, symbols)
	scan.Imports = slices.Grow(scan.Imports, edges)
}

func scanGoPath(rel string, includeTests bool) bool {
	if !strings.HasSuffix(rel, ".go") || (!includeTests && strings.HasSuffix(rel, "_test.go")) {
		return false
	}
	for part := range strings.SplitSeq(rel, "/") {
		if part == "testdata" || strings.HasPrefix(part, "_") || strings.HasPrefix(part, ".") {
			return false
		}
	}
	return true
}

func nestedModules(files []string) []string {
	var dirs []string
	for _, file := range files {
		if path.Base(file) == "go.mod" && file != "go.mod" {
			dirs = append(dirs, path.Dir(file)+"/")
		}
	}
	return dirs
}

func inNestedModule(rel string, dirs []string) bool {
	for _, dir := range dirs {
		if strings.HasPrefix(rel, dir) {
			return true
		}
	}
	return false
}

func scanImportFile(root, rel, module string, opts ImportOptions) (FileFacts, bool, error) {
	src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return FileFacts{}, false, fmt.Errorf("read %s: %w", rel, err)
	}
	match, err := matchBuildContext(rel, src)
	if err != nil {
		return FileFacts{}, false, fmt.Errorf("build constraints in %s: %w", rel, err)
	}
	if !match {
		return FileFacts{}, false, nil
	}
	g, err := parseGoFile(rel, module, src)
	if g.ast == nil {
		return g.facts, false, err
	}
	if !build.Default.CgoEnabled && importsC(g.ast) {
		return FileFacts{}, false, nil
	}
	if !opts.SkipQuality {
		g.facts.Quality = AnalyzeGoQuality(rel, g.set, g.ast, g.facts.File.Lines, g.facts.File.IsTest)
	}
	if opts.NeedSymbols == nil || opts.NeedSymbols(g.facts.Pkg.Path) {
		decls := goDeclarations(&g.facts, g.set, g.ast)
		g.facts.Symbols = shapeSymbols(decls)
		g.facts.Edges = nil
	}
	goImports(&g.facts, g.set, g.ast, module, "")
	return g.facts, true, err
}

// shapeSymbols drops interface members, which are not top-level methods for a layer's declaration-shape policy.
func shapeSymbols(decls []goDecl) []graph.Node {
	symbols := make([]graph.Node, 0, len(decls))
	for _, decl := range decls {
		if _, member := decl.node.(*ast.Field); !member {
			symbols = append(symbols, decl.sym)
		}
	}
	return symbols
}

func importsC(f *ast.File) bool {
	for _, imp := range f.Imports {
		if imp.Path.Value == `"C"` || imp.Path.Value == "`C`" {
			return true
		}
	}
	return false
}

func appendImportFacts(scan *ImportScan, f FileFacts) {
	scan.Files = append(scan.Files, f.File)
	if f.Pkg != nil {
		scan.Packages = append(scan.Packages, *f.Pkg)
	}
	scan.ExtPackages = append(scan.ExtPackages, f.ExtPackages...)
	scan.Symbols = append(scan.Symbols, f.Symbols...)
	scan.Quality = append(scan.Quality, f.Quality...)
	scan.BlankImports = append(scan.BlankImports, f.BlankImports...)
	for _, edge := range f.Edges {
		if edge.Kind == graph.EdgeImports {
			scan.Imports = append(scan.Imports, edge)
		}
	}
}

type importKey struct {
	from, to graph.NodeID
	test     bool
}

type importRollup struct {
	edge  graph.PkgEdge
	files map[string]bool
}

func rollupImports(edges []graph.Edge) []graph.PkgEdge {
	rollups := make(map[importKey]*importRollup)
	for _, edge := range edges {
		if edge.To.Prefix() != "pkg" {
			continue
		}
		from := graph.NodeID("pkg:" + path.Dir(edge.File))
		key := importKey{from, edge.To, edge.IsTest}
		r := rollups[key]
		if r == nil {
			r = &importRollup{edge: graph.PkgEdge{From: from, To: edge.To, IsTest: edge.IsTest},
				files: make(map[string]bool)}
			rollups[key] = r
		}
		r.edge.Sites += max(1, edge.Count)
		r.files[edge.File] = true
	}
	var result []graph.PkgEdge
	for _, r := range rollups {
		r.edge.Files = len(r.files)
		result = append(result, r.edge)
	}
	slices.SortFunc(result, comparePkgEdges)
	return result
}

func comparePkgEdges(a, b graph.PkgEdge) int {
	if c := strings.Compare(string(a.From), string(b.From)); c != 0 {
		return c
	}
	if c := strings.Compare(string(a.To), string(b.To)); c != 0 {
		return c
	}
	if a.IsTest == b.IsTest {
		return 0
	}
	if a.IsTest {
		return 1
	}
	return -1
}
