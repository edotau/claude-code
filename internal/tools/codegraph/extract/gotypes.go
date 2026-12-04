package extract

import (
	"context"
	"fmt"
	"go/ast"
	"go/build"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

type TypedPackage struct {
	Dir           string
	ImportPath    string
	APIHash       string
	TypeErrors    int
	FallbackFiles []string
	Symbols       []graph.Node
	Edges         []graph.Edge
	ExtPackages   []graph.Node
	DroppedCalls  int
}

type TypedBatch struct {
	Context         string
	Packages        []TypedPackage
	Implements      []graph.Edge
	InterfaceFanout []graph.Edge
}

type interfaceSite struct {
	edge   graph.Edge
	iface  *types.Interface
	method *types.Func
}

type typedResolver struct {
	root   string
	module string
	dirs   map[*types.Package]string
	sites  []interfaceSite
}

func LoadTyped(ctx context.Context, root, module string, patterns []string, includeTests bool) (TypedBatch, error) {
	batch := TypedBatch{Context: fmt.Sprintf("%s/%s", build.Default.GOOS, build.Default.GOARCH)}
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	absolute, err := filepath.Abs(root)
	if err != nil {
		return batch, err
	}
	mode := packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes |
		packages.NeedTypesInfo | packages.NeedImports | packages.NeedModule
	pkgs, err := packages.Load(&packages.Config{Context: ctx, Dir: absolute, Mode: mode, Tests: includeTests}, patterns...)
	if err != nil {
		return batch, fmt.Errorf("load Go packages: %w", err)
	}
	r := typedResolver{root: absolute, module: module, dirs: packageDirs(pkgs, module)}
	for _, pkg := range selectedPackages(pkgs, module, includeTests) {
		if err := ctx.Err(); err != nil {
			return batch, err
		}
		batch.Packages = append(batch.Packages, r.resolvePackage(pkg))
	}
	batch.Packages = mergeTypedPackages(batch.Packages)
	batch.Implements = r.resolveImplements(pkgs)
	batch.InterfaceFanout = r.interfaceFanout(pkgs)
	return batch, ctx.Err()
}

func loadedLocal(pkg *packages.Package, module string, tests bool) bool {
	if OriginForImport(localImportPath(pkg), module) != graph.OriginLocal {
		return false
	}
	if pkg.Name == "main" && strings.HasSuffix(pkg.PkgPath, ".test") {
		return false
	}
	return tests || (!strings.HasSuffix(pkg.Name, "_test") && !strings.Contains(pkg.ID, " ["))
}

func selectedPackages(pkgs []*packages.Package, module string, tests bool) []*packages.Package {
	augmented := make(map[string]bool)
	for _, pkg := range pkgs {
		if tests && strings.Contains(pkg.ID, " [") {
			augmented[pkg.PkgPath] = true
		}
	}
	var selected []*packages.Package
	for _, pkg := range pkgs {
		if !loadedLocal(pkg, module, tests) {
			continue
		}
		if augmented[pkg.PkgPath] && !strings.Contains(pkg.ID, " [") {
			continue
		}
		selected = append(selected, pkg)
	}
	return selected
}

func packageDirs(pkgs []*packages.Package, module string) map[*types.Package]string {
	dirs := make(map[*types.Package]string)
	packages.Visit(pkgs, nil, func(pkg *packages.Package) {
		imp := localImportPath(pkg)
		if pkg.Types == nil || OriginForImport(imp, module) != graph.OriginLocal {
			return
		}
		dirs[pkg.Types] = importDir(imp, module)
	})
	return dirs
}

func localImportPath(pkg *packages.Package) string {
	if strings.HasSuffix(pkg.Name, "_test") {
		return strings.TrimSuffix(pkg.PkgPath, "_test")
	}
	return pkg.PkgPath
}

func (r *typedResolver) resolvePackage(pkg *packages.Package) TypedPackage {
	imp := localImportPath(pkg)
	result := TypedPackage{Dir: importDir(imp, r.module), ImportPath: imp, TypeErrors: len(pkg.Errors)}
	bad, allBad := r.errorFiles(pkg)
	seen := make(map[string]bool)
	for _, file := range pkg.Syntax {
		rel := r.relative(pkg.Fset.PositionFor(file.Pos(), false).Filename)
		if rel == "" {
			continue
		}
		seen[rel] = true
		if allBad || bad[rel] || !r.resolveFile(pkg, file, rel, &result) {
			result.FallbackFiles = append(result.FallbackFiles, rel)
		}
	}
	for _, file := range pkg.GoFiles {
		rel := r.relative(file)
		if rel != "" && !seen[rel] {
			result.FallbackFiles = append(result.FallbackFiles, rel)
		}
	}
	result.APIHash = exportedAPIHash(result.Symbols)
	result.Edges = coalescedEdges(result.Edges)
	result.ExtPackages = sortedNodes(result.ExtPackages)
	return result
}

func (r *typedResolver) relative(filename string) string {
	if !filepath.IsAbs(filename) {
		filename = filepath.Join(r.root, filename)
	}
	rel, err := filepath.Rel(r.root, filename)
	if err != nil {
		return ""
	}
	return cleanRelative(filepath.ToSlash(rel))
}

func (r *typedResolver) errorFiles(pkg *packages.Package) (map[string]bool, bool) {
	bad := make(map[string]bool)
	allBad := false
	position := regexp.MustCompile(`:\d+(?::\d+)?$`)
	for _, failure := range pkg.Errors {
		filename := position.ReplaceAllString(failure.Pos, "")
		if filename == "" || filename == "-" {
			allBad = true
			continue
		}
		if !filepath.IsAbs(filename) && !pathExists(r.root, filename) {
			filename = filepath.Join(pkg.Dir, filename)
		}
		rel := r.relative(filename)
		if rel == "" || !pathExists(r.root, rel) {
			allBad = true
		} else {
			bad[rel] = true
		}
	}
	return bad, allBad
}

func (r *typedResolver) resolveFile(pkg *packages.Package, file *ast.File, rel string, result *TypedPackage) bool {
	if pkg.Types == nil || pkg.TypesInfo == nil {
		return false
	}
	src, err := os.ReadFile(filepath.Join(r.root, filepath.FromSlash(rel)))
	if err != nil {
		return false
	}
	facts := newFacts(rel, src, graph.LangGo, r.module)
	facts.File.Generated = generatedSource(src)
	facts.File.IsTest = facts.File.IsTest || strings.HasSuffix(file.Name.Name, "_test")
	decls := goDeclarations(&facts, pkg.Fset, file)
	for _, decl := range decls {
		obj := pkg.TypesInfo.Defs[decl.name]
		if obj != nil {
			decl.sym.Sig = compactSignature(obj)
			decl.sym.FQN = result.ImportPath + "." + symbolSuffix(decl.sym)
		}
		result.Symbols = append(result.Symbols, decl.sym)
		w := typedWalk{resolver: r, pkg: pkg, result: result, decl: decl, file: rel,
			skip: make(map[*ast.Ident]bool), embed: embeddingUses(decl.node)}
		ast.Inspect(decl.node, w.visit)
	}
	return true
}

func compactSignature(obj types.Object) string {
	return strings.Join(strings.Fields(types.ObjectString(obj, func(p *types.Package) string { return p.Path() })), " ")
}

func symbolSuffix(sym graph.Node) string {
	key := sym.Name
	if sym.Recv != "" {
		key = sym.Recv + "." + key
	}
	if sym.Name == "init" && sym.Recv == "" {
		key += "#" + filepath.Base(sym.File)
	}
	return key
}

func exportedAPIHash(symbols []graph.Node) string {
	var api []string
	for _, sym := range symbols {
		if sym.Exported && !sym.IsTest {
			api = append(api, sym.FQN+" "+sym.Sig)
		}
	}
	slices.Sort(api)
	return fsx.SHA256Bytes([]byte(strings.Join(slices.Compact(api), "\n")))
}

func mergeTypedPackages(pkgs []TypedPackage) []TypedPackage {
	merged := make(map[string]*TypedPackage)
	for _, pkg := range pkgs {
		p := merged[pkg.Dir]
		if p == nil {
			copy := pkg
			merged[pkg.Dir] = &copy
			continue
		}
		p.Symbols = append(p.Symbols, pkg.Symbols...)
		p.Edges = append(p.Edges, pkg.Edges...)
		p.ExtPackages = append(p.ExtPackages, pkg.ExtPackages...)
		p.FallbackFiles = append(p.FallbackFiles, pkg.FallbackFiles...)
		p.TypeErrors += pkg.TypeErrors
		p.DroppedCalls += pkg.DroppedCalls
	}
	var result []TypedPackage
	for _, pkg := range merged {
		pkg.Symbols = sortedNodes(pkg.Symbols)
		pkg.Edges = sortedEdges(pkg.Edges)
		pkg.ExtPackages = sortedNodes(pkg.ExtPackages)
		slices.Sort(pkg.FallbackFiles)
		pkg.FallbackFiles = slices.Compact(pkg.FallbackFiles)
		pkg.APIHash = exportedAPIHash(pkg.Symbols)
		result = append(result, *pkg)
	}
	slices.SortFunc(result, func(a, b TypedPackage) int { return strings.Compare(a.Dir, b.Dir) })
	return result
}

type typedWalk struct {
	resolver *typedResolver
	pkg      *packages.Package
	result   *TypedPackage
	decl     goDecl
	file     string
	skip     map[*ast.Ident]bool
	embed    map[*ast.Ident]bool
}

func (w *typedWalk) visit(node ast.Node) bool {
	switch n := node.(type) {
	case *ast.CallExpr:
		w.call(n)
	case *ast.SelectorExpr:
		w.selector(n)
	case *ast.Ident:
		if !w.skip[n] {
			via := ""
			if w.embed[n] {
				via = "embed"
			}
			w.reference(w.pkg.TypesInfo.Uses[n], n.Pos(), via)
		}
	}
	return true
}

func (w *typedWalk) call(call *ast.CallExpr) {
	if value, ok := w.pkg.TypesInfo.Types[call.Fun]; ok && value.IsType() {
		return
	}
	var obj types.Object
	var id *ast.Ident
	var selection *types.Selection
	switch fun := unwrapped(call.Fun).(type) {
	case *ast.Ident:
		id, obj = fun, w.pkg.TypesInfo.Uses[fun]
	case *ast.SelectorExpr:
		id, obj = fun.Sel, w.pkg.TypesInfo.Uses[fun.Sel]
		selection = w.pkg.TypesInfo.Selections[fun]
		if selection != nil {
			obj = selection.Obj()
		}
	case *ast.FuncLit:
		return
	}
	if _, ok := obj.(*types.Builtin); ok {
		return
	}
	fn, ok := obj.(*types.Func)
	if !ok {
		w.result.DroppedCalls++
		return
	}
	w.skip[id] = true
	edge, ok := w.objectEdge(fn, graph.EdgeCalls, call.Pos(), "")
	if !ok {
		w.result.DroppedCalls++
		return
	}
	w.result.Edges = append(w.result.Edges, edge)
	w.recordInterface(selection, fn, edge)
}

func (w *typedWalk) selector(sel *ast.SelectorExpr) {
	if w.skip[sel.Sel] {
		return
	}
	selection := w.pkg.TypesInfo.Selections[sel]
	if selection == nil {
		return
	}
	w.skip[sel.Sel] = true
	w.reference(selection.Obj(), sel.Sel.Pos(), "")
}

func (w *typedWalk) reference(obj types.Object, pos token.Pos, via string) {
	if edge, ok := w.objectEdge(obj, graph.EdgeReferences, pos, via); ok {
		w.result.Edges = append(w.result.Edges, edge)
	}
}

func (w *typedWalk) objectEdge(obj types.Object, kind graph.EdgeKind, pos token.Pos, via string) (graph.Edge, bool) {
	id, ext, ok := w.resolver.objectID(obj)
	if !ok {
		return graph.Edge{}, false
	}
	if ext != "" {
		origin := OriginForImport(ext, w.resolver.module)
		w.result.ExtPackages = append(w.result.ExtPackages, externalPackage(ext, graph.LangGo, origin))
		if via == "" {
			via = obj.Name()
		}
	}
	return graph.Edge{From: w.decl.sym.ID, To: id, Kind: kind, Tier: graph.TierExact,
		File: w.file, Line: sourceLine(w.pkg.Fset, pos), Count: 1, Via: via, IsTest: w.decl.sym.IsTest}, true
}

func (r *typedResolver) objectID(obj types.Object) (graph.NodeID, string, bool) {
	if !graphObject(obj) {
		return "", "", false
	}
	imp := obj.Pkg().Path()
	if !r.localPackage(obj.Pkg()) {
		return graph.NodeID("ext:" + imp), imp, true
	}
	dir, ok := r.dirs[obj.Pkg()]
	if !ok {
		dir = importDir(imp, r.module)
	}
	name := obj.Name()
	if fn, ok := obj.(*types.Func); ok {
		sig := fn.Type().(*types.Signature)
		if sig.Recv() != nil {
			recv := namedType(sig.Recv().Type())
			if recv == nil {
				return "", "", false
			}
			name = recv.Obj().Name() + "." + name
		}
	}
	return graph.NodeID("sym:" + dir + "." + name), "", true
}

func (r *typedResolver) localPackage(pkg *types.Package) bool {
	_, known := r.dirs[pkg]
	return known || OriginForImport(pkg.Path(), r.module) == graph.OriginLocal
}

func graphObject(obj types.Object) bool {
	if obj == nil || obj.Pkg() == nil || obj.Name() == "_" {
		return false
	}
	switch obj.(type) {
	case *types.Func:
		return true
	case *types.Var, *types.Const, *types.TypeName:
		return obj.Parent() == obj.Pkg().Scope()
	}
	return false
}

func namedType(t types.Type) *types.Named {
	t = types.Unalias(t)
	if pointer, ok := t.(*types.Pointer); ok {
		t = types.Unalias(pointer.Elem())
	}
	named, _ := t.(*types.Named)
	return named
}

func (w *typedWalk) recordInterface(selection *types.Selection, fn *types.Func, edge graph.Edge) {
	if selection == nil {
		return
	}
	named := namedType(selection.Recv())
	if named == nil || named.Obj().Pkg() == nil {
		return
	}
	if !w.resolver.localPackage(named.Obj().Pkg()) {
		return
	}
	iface, ok := named.Underlying().(*types.Interface)
	if ok && iface.NumMethods() > 0 {
		w.resolver.sites = append(w.resolver.sites, interfaceSite{edge: edge, iface: iface, method: fn})
	}
}

func embeddingUses(node ast.Node) map[*ast.Ident]bool {
	uses := make(map[*ast.Ident]bool)
	ast.Inspect(node, func(n ast.Node) bool {
		var fields *ast.FieldList
		switch n := n.(type) {
		case *ast.StructType:
			fields = n.Fields
		case *ast.InterfaceType:
			fields = n.Methods
		}
		if fields != nil {
			markEmbeddings(fields, uses)
		}
		return true
	})
	return uses
}

func markEmbeddings(fields *ast.FieldList, uses map[*ast.Ident]bool) {
	for _, field := range fields.List {
		if len(field.Names) != 0 {
			continue
		}
		ast.Inspect(field.Type, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				uses[id] = true
			}
			return true
		})
	}
}

type namedSymbol struct {
	named  *types.Named
	id     graph.NodeID
	file   string
	line   int
	isTest bool
}

// ResolveImplements compares every local named type in this load, including packages supplied by incremental callers.
func ResolveImplements(pkgs []*packages.Package, module string) []graph.Edge {
	r := typedResolver{module: module, dirs: packageDirs(pkgs, module)}
	return r.resolveImplements(pkgs)
}

func (r *typedResolver) resolveImplements(pkgs []*packages.Package) []graph.Edge {
	concrete, interfaces := r.namedSymbols(pkgs)
	var edges []graph.Edge
	for _, typ := range concrete {
		for _, iface := range interfaces {
			if !implementsNamed(typ.named, iface.named.Underlying().(*types.Interface)) {
				continue
			}
			edges = append(edges, graph.Edge{From: typ.id, To: iface.id, Kind: graph.EdgeImplements,
				Tier: graph.TierExact, File: typ.file, Line: typ.line, Count: 1, IsTest: typ.isTest || iface.isTest})
		}
	}
	return sortedEdges(edges)
}

func (r *typedResolver) namedSymbols(pkgs []*packages.Package) ([]namedSymbol, []namedSymbol) {
	var concrete, interfaces []namedSymbol
	seen := make(map[*types.Named]bool)
	packages.Visit(pkgs, nil, func(pkg *packages.Package) {
		if pkg.Types == nil || !loadedLocal(pkg, r.module, true) {
			return
		}
		for _, named := range packageNamedTypes(pkg) {
			if seen[named] {
				continue
			}
			seen[named] = true
			sym := r.namedSymbol(pkg, named.Obj(), named)
			if iface, ok := named.Underlying().(*types.Interface); ok {
				if iface.Complete().NumMethods() > 0 && iface.IsMethodSet() {
					interfaces = append(interfaces, sym)
				}
			} else {
				concrete = append(concrete, sym)
			}
		}
	})
	return concrete, interfaces
}

func packageNamedTypes(pkg *packages.Package) []*types.Named {
	var result []*types.Named
	for _, name := range pkg.Types.Scope().Names() {
		obj, ok := pkg.Types.Scope().Lookup(name).(*types.TypeName)
		if !ok || obj.IsAlias() {
			continue
		}
		if named, ok := obj.Type().(*types.Named); ok {
			result = append(result, named)
		}
	}
	return result
}

func (r *typedResolver) namedSymbol(pkg *packages.Package, obj *types.TypeName, named *types.Named) namedSymbol {
	id, _, _ := r.objectID(obj)
	sym := namedSymbol{named: named, id: id, isTest: strings.HasSuffix(pkg.Name, "_test")}
	if pkg.Fset != nil && obj.Pos().IsValid() {
		pos := pkg.Fset.PositionFor(obj.Pos(), false)
		root := r.root
		if root == "" && pkg.Module != nil {
			root = pkg.Module.Dir
		}
		owner := typedResolver{root: root}
		sym.file, sym.line = owner.relative(pos.Filename), pos.Line
		sym.isTest = sym.isTest || strings.HasSuffix(sym.file, "_test.go")
	}
	return sym
}

func implementsNamed(named *types.Named, iface *types.Interface) bool {
	return types.Implements(named, iface) || types.Implements(types.NewPointer(named), iface)
}

func (r *typedResolver) interfaceFanout(pkgs []*packages.Package) []graph.Edge {
	concrete, _ := r.namedSymbols(pkgs)
	var edges []graph.Edge
	for _, site := range r.sites {
		edges = append(edges, r.fanoutSite(site, concrete)...)
	}
	return coalescedEdges(edges)
}

func (r *typedResolver) fanoutSite(site interfaceSite, concrete []namedSymbol) []graph.Edge {
	var edges []graph.Edge
	for _, typ := range concrete {
		if !implementsNamed(typ.named, site.iface) {
			continue
		}
		selection := types.NewMethodSet(types.NewPointer(typ.named)).Lookup(site.method.Pkg(), site.method.Name())
		if selection == nil {
			continue
		}
		id, _, ok := r.objectID(selection.Obj())
		if !ok {
			continue
		}
		edge := site.edge
		edge.To, edge.Tier, edge.Via = id, graph.TierInferred, string(site.edge.To)
		edge.IsTest = edge.IsTest || typ.isTest
		edges = append(edges, edge)
	}
	return sortedEdges(edges)
}
