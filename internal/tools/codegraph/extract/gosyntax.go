package extract

import (
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/core/graph"
)

type pkgCandKey struct {
	root    string
	dir     string
	module  string
	pkgName string
	isTest  bool
}

type pkgCandEntry struct {
	once  sync.Once
	index map[string][]graph.Node
	files map[string]bool
	err   error
}

type dirEntriesCell struct {
	once    sync.Once
	entries []string
	err     error
}

type parsedFileKey struct {
	root   string
	rel    string
	module string
}

type parsedFileEntry struct {
	src []byte
	g   goFile
	err error
}

type GoExtractor struct {
	mu          sync.Mutex
	dirs        map[string]*dirEntriesCell
	pkgCands    map[pkgCandKey]*pkgCandEntry
	parsedFiles map[parsedFileKey]parsedFileEntry
}

func NewGoExtractor() *GoExtractor            { return &GoExtractor{} }
func (*GoExtractor) Lang() graph.Lang         { return graph.LangGo }
func (*GoExtractor) Supports(rel string) bool { return strings.HasSuffix(rel, ".go") }

type goDecl struct {
	node ast.Node
	name *ast.Ident
	sym  graph.Node
}

type goFile struct {
	facts FileFacts
	set   *token.FileSet
	ast   *ast.File
	decls []goDecl
	names fileNames
}

func (e *GoExtractor) Extract(ctx context.Context, root, rel, module string, src []byte) (FileFacts, error) {
	if err := ctx.Err(); err != nil {
		return FileFacts{}, err
	}
	g, err := e.parseForExtract(root, rel, module, src)
	if g.ast == nil {
		return g.facts, err
	}
	g.names = resolveNames(g.ast)
	aliases := goImports(&g.facts, g.set, g.ast, module, root)
	candidates, candidateErr := e.packageCandidates(ctx, root, rel, module, g)
	if candidateErr != nil {
		return g.facts, candidateErr
	}
	for _, decl := range g.decls {
		walkSyntax(&g, decl, aliases, candidates, module)
	}
	g.facts.Edges = coalescedEdges(g.facts.Edges)
	return g.facts, err
}

func (e *GoExtractor) parseForExtract(root, rel, module string, src []byte) (goFile, error) {
	if root != "" {
		if g, err, ok := e.takeParsed(root, rel, module, src); ok {
			if g.ast != nil {
				g.facts.Quality = AnalyzeGoQuality(rel, g.set, g.ast, g.facts.File.Lines, g.facts.File.IsTest)
			}
			return g, err
		}
	}
	return parseGo(rel, module, src)
}

func (e *GoExtractor) takeParsed(root, rel, module string, src []byte) (goFile, error, bool) {
	key := parsedFileKey{root: root, rel: rel, module: module}
	e.mu.Lock()
	entry, ok := e.parsedFiles[key]
	if ok {
		delete(e.parsedFiles, key)
	}
	e.mu.Unlock()
	if !ok || !bytes.Equal(entry.src, src) {
		return goFile{}, nil, false
	}
	return entry.g, entry.err, true
}

func (e *GoExtractor) storeParsed(root, rel, module string, src []byte, g goFile, err error) {
	key := parsedFileKey{root: root, rel: rel, module: module}
	e.mu.Lock()
	if e.parsedFiles == nil {
		e.parsedFiles = make(map[parsedFileKey]parsedFileEntry, 32)
	}
	if _, exists := e.parsedFiles[key]; !exists {
		e.parsedFiles[key] = parsedFileEntry{src: src, g: g, err: err}
	}
	e.mu.Unlock()
}

func parseGo(rel, module string, src []byte) (goFile, error) {
	g, err := parseGoDecls(rel, module, src)
	if g.ast != nil {
		g.facts.Quality = AnalyzeGoQuality(rel, g.set, g.ast, g.facts.File.Lines, g.facts.File.IsTest)
	}
	return g, err
}

// Symbols returns the declarations Extract would report for one file, without resolving names, edges or quality.
func (*GoExtractor) Symbols(ctx context.Context, rel, module string, src []byte) []graph.Node {
	if ctx.Err() != nil {
		return nil
	}
	g, _ := parseGoDecls(rel, module, src)
	return g.facts.Symbols
}

func parseGoDecls(rel, module string, src []byte) (goFile, error) {
	g, err := parseGoFile(rel, module, src)
	if g.ast != nil {
		g.facts.Edges = append(g.facts.Edges, factEdge(&g.facts, g.facts.Pkg.ID, g.facts.File.ID, graph.EdgeDeclares, 1))
		g.decls = goDeclarations(&g.facts, g.set, g.ast)
	}
	return g, err
}

func parseGoFile(rel, module string, src []byte) (goFile, error) {
	g := goFile{facts: newFacts(rel, src, graph.LangGo, module), set: token.NewFileSet()}
	f, err := parser.ParseFile(g.set, rel, src, parser.ParseComments|parser.AllErrors|parser.SkipObjectResolution)
	g.ast = f
	g.facts.Unparsed = err != nil
	g.facts.File.Generated = generatedSource(src)
	if f == nil {
		return g, err
	}
	g.facts.Pkg.Name = strings.TrimSuffix(f.Name.Name, "_test")
	g.facts.File.IsTest = g.facts.File.IsTest || strings.HasSuffix(f.Name.Name, "_test")
	return g, err
}

var (
	generatedSourceMarker = []byte("DO NOT EDIT.")
	generatedSourceRe     = regexp.MustCompile(`(?m)^// Code generated .* DO NOT EDIT\.$`)
)

func generatedSource(src []byte) bool {
	if !bytes.Contains(src, generatedSourceMarker) {
		return false
	}
	return generatedSourceRe.Match(src)
}

func goDeclarations(facts *FileFacts, set *token.FileSet, f *ast.File) []goDecl {
	var decls []goDecl
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			recv, kind := "", graph.SymFunc
			if d.Recv != nil && len(d.Recv.List) > 0 {
				recv, kind = receiverName(d.Recv.List[0].Type), graph.SymMethod
			}
			decls = appendGoDecl(decls, facts, set, d, d.Name, recv, kind, d.Pos())
		case *ast.GenDecl:
			decls = generalDeclarations(decls, facts, set, d)
		}
	}
	return decls
}

func generalDeclarations(decls []goDecl, f *FileFacts, set *token.FileSet, d *ast.GenDecl) []goDecl {
	for _, spec := range d.Specs {
		start := spec.Pos()
		if !d.Lparen.IsValid() {
			start = d.Pos()
		}
		switch s := spec.(type) {
		case *ast.TypeSpec:
			kind := graph.SymType
			iface, ok := s.Type.(*ast.InterfaceType)
			if ok {
				kind = graph.SymInterface
			}
			decls = appendGoDecl(decls, f, set, s, s.Name, "", kind, start)
			if ok && s.Name.Name != "_" {
				decls = interfaceDeclarations(decls, f, set, s.Name.Name, iface)
			}
		case *ast.ValueSpec:
			kind := graph.SymVar
			if d.Tok == token.CONST {
				kind = graph.SymConst
			}
			for _, name := range s.Names {
				decls = appendGoDecl(decls, f, set, s, name, "", kind, start)
			}
		}
	}
	return decls
}

func interfaceDeclarations(decls []goDecl, f *FileFacts, set *token.FileSet, recv string, iface *ast.InterfaceType) []goDecl {
	for _, field := range iface.Methods.List {
		for _, name := range field.Names {
			decls = appendGoDecl(decls, f, set, field, name, recv, graph.SymMethod, field.Pos())
		}
	}
	return decls
}

func appendGoDecl(decls []goDecl, f *FileFacts, set *token.FileSet, n ast.Node,
	name *ast.Ident, recv string, kind graph.SymbolKind, start token.Pos) []goDecl {
	if name.Name == "_" {
		return decls
	}
	sym := addSymbol(f, name.Name, recv, kind, sourceLine(set, start), sourceEnd(set, n))
	sym.Exported = ast.IsExported(name.Name)
	f.Symbols[len(f.Symbols)-1] = sym
	return append(decls, goDecl{node: n, name: name, sym: sym})
}

func receiverName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.StarExpr:
		return receiverName(e.X)
	case *ast.IndexExpr:
		return receiverName(e.X)
	case *ast.IndexListExpr:
		return receiverName(e.X)
	case *ast.ParenExpr:
		return receiverName(e.X)
	}
	return ""
}

func goImports(f *FileFacts, set *token.FileSet, file *ast.File, module, root string) map[string]string {
	aliases := make(map[string]string)
	for _, spec := range file.Imports {
		imp, err := strconv.Unquote(spec.Path.Value)
		if err != nil || imp == "C" {
			continue
		}
		origin := OriginForImport(imp, module)
		target := graph.NodeID("ext:" + imp)
		if origin == graph.OriginLocal {
			target = graph.NodeID("pkg:" + importDir(imp, module))
		} else {
			f.ExtPackages = append(f.ExtPackages, externalPackage(imp, graph.LangGo, origin))
		}
		line := sourceLine(set, spec.Pos())
		f.Edges = append(f.Edges, factEdge(f, f.File.ID, target, graph.EdgeImports, line))
		alias := importAlias(root, imp, module)
		if spec.Name != nil {
			alias = spec.Name.Name
		}
		if alias == "_" && origin == graph.OriginLocal {
			f.BlankImports = append(f.BlankImports, BlankImport{FromPkg: f.Pkg.Path,
				ToPkg: importDir(imp, module), File: f.File.Path, Line: line, IsTest: f.File.IsTest})
		}
		if alias != "_" && alias != "." {
			aliases[alias] = imp
		}
	}
	f.ExtPackages = sortedNodes(f.ExtPackages)
	return aliases
}

func importAlias(root, imp, module string) string {
	base := path.Base(imp)
	if strings.HasPrefix(base, "v") {
		if _, err := strconv.Atoi(base[1:]); err == nil {
			base = path.Base(path.Dir(imp))
		}
	}
	if root == "" || OriginForImport(imp, module) != graph.OriginLocal {
		return base
	}
	dir := filepath.Join(root, filepath.FromSlash(importDir(imp, module)))
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, entry.Name()), nil, parser.PackageClauseOnly)
		if err == nil {
			return f.Name.Name
		}
	}
	return base
}

func (e *GoExtractor) dirGoFiles(root, dir string) ([]string, error) {
	key := root + "\x00" + dir
	e.mu.Lock()
	if e.dirs == nil {
		e.dirs = make(map[string]*dirEntriesCell)
	}
	cell := e.dirs[key]
	if cell == nil {
		cell = &dirEntriesCell{}
		e.dirs[key] = cell
	}
	e.mu.Unlock()
	cell.once.Do(func() {
		entries, err := os.ReadDir(filepath.Join(root, filepath.FromSlash(dir)))
		if os.IsNotExist(err) {
			return
		}
		if err != nil {
			cell.err = fmt.Errorf("list Go siblings: %w", err)
			return
		}
		files := make([]string, 0, len(entries))
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".go") {
				files = append(files, path.Join(dir, entry.Name()))
			}
		}
		cell.entries = files
	})
	return cell.entries, cell.err
}

func (e *GoExtractor) packageCandidates(ctx context.Context, root, rel, module string, current goFile) (map[string][]graph.Node, error) {
	if root == "" {
		return candidateIndex(append([]graph.Node(nil), current.facts.Symbols...)), nil
	}
	key := pkgCandKey{
		root: root, dir: path.Dir(rel), module: module,
		pkgName: current.ast.Name.Name, isTest: current.facts.File.IsTest,
	}
	cell := e.pkgCandCell(key)
	cell.once.Do(func() { e.populatePkgCandidates(cell, key) })
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cell.err != nil {
		return nil, cell.err
	}
	if cell.files[rel] {
		return cell.index, nil
	}
	nodes := make([]graph.Node, 0, len(current.facts.Symbols)+len(cell.index))
	nodes = append(nodes, current.facts.Symbols...)
	for _, group := range cell.index {
		nodes = append(nodes, group...)
	}
	return candidateIndex(nodes), nil
}

func (e *GoExtractor) pkgCandCell(key pkgCandKey) *pkgCandEntry {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.pkgCands == nil {
		e.pkgCands = make(map[pkgCandKey]*pkgCandEntry)
	}
	cell := e.pkgCands[key]
	if cell == nil {
		cell = &pkgCandEntry{}
		e.pkgCands[key] = cell
	}
	return cell
}

func (e *GoExtractor) populatePkgCandidates(cell *pkgCandEntry, key pkgCandKey) {
	entries, err := e.dirGoFiles(key.root, key.dir)
	if err != nil {
		cell.err = err
		return
	}
	targets := make([]string, 0, len(entries))
	for _, other := range entries {
		if scanGoPath(other, key.isTest) {
			targets = append(targets, other)
		}
	}
	results := e.loadSiblingSymbols(key, targets)
	var nodes []graph.Node
	included := make(map[string]bool, len(targets))
	for i, syms := range results {
		if syms != nil {
			included[targets[i]] = true
			nodes = append(nodes, syms...)
		}
	}
	cell.files = included
	cell.index = candidateIndex(nodes)
}

func (e *GoExtractor) loadSiblingSymbols(key pkgCandKey, targets []string) [][]graph.Node {
	results := make([][]graph.Node, len(targets))
	if len(targets) < 16 {
		for i, other := range targets {
			if syms, ok := e.siblingSymbolsChecked(key.root, other, key.module, key.pkgName); ok {
				results[i] = syms
			}
		}
		return results
	}
	workers := min(runtime.GOMAXPROCS(0), len(targets))
	chunk := (len(targets) + workers - 1) / workers
	var wg sync.WaitGroup
	for w := range workers {
		lo := w * chunk
		hi := min(lo+chunk, len(targets))
		if lo >= hi {
			continue
		}
		wg.Go(func() {
			for i := lo; i < hi; i++ {
				if syms, ok := e.siblingSymbolsChecked(key.root, targets[i], key.module, key.pkgName); ok {
					results[i] = syms
				}
			}
		})
	}
	wg.Wait()
	return results
}

func (e *GoExtractor) siblingSymbolsChecked(root, rel, module, pkgName string) ([]graph.Node, bool) {
	src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil || !MatchBuildContext(rel, src) {
		return nil, false
	}
	g, parseErr := parseGoDecls(rel, module, src)
	if g.ast == nil || g.ast.Name.Name != pkgName {
		return nil, false
	}
	syms := append([]graph.Node(nil), g.facts.Symbols...)
	e.storeParsed(root, rel, module, src, g, parseErr)
	return syms, true
}

func candidateIndex(nodes []graph.Node) map[string][]graph.Node {
	index := make(map[string][]graph.Node)
	for _, node := range sortedNodes(nodes) {
		index[node.Name] = append(index[node.Name], node)
	}
	return index
}

type syntaxWalk struct {
	g          *goFile
	decl       goDecl
	aliases    map[string]string
	candidates map[string][]graph.Node
	module     string
	skip       map[*ast.Ident]bool
}

func walkSyntax(g *goFile, decl goDecl, aliases map[string]string, candidates map[string][]graph.Node, module string) {
	w := syntaxWalk{g: g, decl: decl, aliases: aliases, candidates: candidates, module: module,
		skip: make(map[*ast.Ident]bool)}
	ast.Inspect(decl.node, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			w.call(n)
		case *ast.SelectorExpr:
			w.selector(n)
		case *ast.Ident:
			w.identifier(n)
		}
		return true
	})
}

func unwrapped(expr ast.Expr) ast.Expr {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return unwrapped(e.X)
	case *ast.IndexExpr:
		return unwrapped(e.X)
	case *ast.IndexListExpr:
		return unwrapped(e.X)
	}
	return expr
}

// call records a call edge; function literals have no symbol, so the enclosing declaration stays the owner.
func (w *syntaxWalk) call(call *ast.CallExpr) {
	switch fun := unwrapped(call.Fun).(type) {
	case *ast.Ident:
		w.skip[fun] = true
		if types.Universe.Lookup(fun.Name) != nil && w.g.names.unresolved(fun) {
			return
		}
		if !w.packageIdent(fun) {
			w.g.facts.DroppedCalls++
			return
		}
		w.emitCandidates(fun.Name, false, graph.EdgeCalls, fun.Pos())
	case *ast.SelectorExpr:
		w.skip[fun.Sel] = true
		if w.qualified(fun, graph.EdgeCalls) {
			return
		}
		w.emitCandidates(fun.Sel.Name, true, graph.EdgeCalls, fun.Sel.Pos())
	case *ast.FuncLit:
	default:
		w.g.facts.DroppedCalls++
	}
}

func (w *syntaxWalk) packageIdent(id *ast.Ident) bool {
	return w.g.names.unresolved(id) || w.g.names.topLevel(id)
}

func (w *syntaxWalk) selector(sel *ast.SelectorExpr) {
	if w.skip[sel.Sel] {
		return
	}
	w.skip[sel.Sel] = true
	if !w.qualified(sel, graph.EdgeReferences) {
		w.emitCandidates(sel.Sel.Name, true, graph.EdgeReferences, sel.Sel.Pos())
	}
}

func (w *syntaxWalk) identifier(id *ast.Ident) {
	if w.skip[id] || id == w.decl.name || !w.packageIdent(id) {
		return
	}
	if w.g.names.declaring(id) {
		return
	}
	w.emitCandidates(id.Name, false, graph.EdgeReferences, id.Pos())
}

func (w *syntaxWalk) qualified(sel *ast.SelectorExpr, kind graph.EdgeKind) bool {
	id, ok := sel.X.(*ast.Ident)
	if !ok || !w.g.names.unresolved(id) || w.aliases[id.Name] == "" {
		return false
	}
	w.skip[id] = true
	imp := w.aliases[id.Name]
	target, via := graph.NodeID("ext:"+imp), sel.Sel.Name
	if OriginForImport(imp, w.module) == graph.OriginLocal {
		target, via = graph.NodeID("sym:"+importDir(imp, w.module)+"."+sel.Sel.Name), ""
	}
	edge := factEdge(&w.g.facts, w.decl.sym.ID, target, kind, sourceLine(w.g.set, sel.Sel.Pos()))
	edge.Via = via
	w.g.facts.Edges = append(w.g.facts.Edges, edge)
	return true
}

func syntaxCandidates(nodes []graph.Node, method bool) []graph.Node {
	var candidates []graph.Node
	for _, node := range nodes {
		if (node.Recv != "") == method {
			candidates = append(candidates, node)
		}
	}
	return candidates
}

func (w *syntaxWalk) emitCandidates(name string, method bool, kind graph.EdgeKind, pos token.Pos) {
	candidates := syntaxCandidates(w.candidates[name], method)
	if len(candidates) == 0 || len(candidates) > 5 {
		if kind == graph.EdgeCalls {
			w.g.facts.DroppedCalls++
		}
		return
	}
	for _, node := range candidates {
		edge := factEdge(&w.g.facts, w.decl.sym.ID, node.ID, kind, sourceLine(w.g.set, pos))
		if kind == graph.EdgeCalls && (node.SymKind == graph.SymType || node.SymKind == graph.SymInterface) {
			edge.Kind = graph.EdgeReferences
		}
		if len(candidates) > 1 {
			edge.Tier = graph.TierAmbiguous
		}
		w.g.facts.Edges = append(w.g.facts.Edges, edge)
	}
}
