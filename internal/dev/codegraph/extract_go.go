package codegraph

import (
	"bufio"
	"cmp"
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Extractor extracts symbols and dependency edges from one repository source file.
type Extractor interface {
	Supports(rel string) bool
	Extract(ctx context.Context, absPath, relPath, module string) (FileFacts, error)
}

// FileFacts holds the extracted symbols and edges for one repository file.
type FileFacts struct {
	Path    string
	Pkg     string
	MtimeNs int64
	Size    int64
	Symbols []Symbol
	Edges   []Edge
}

// Symbol is one top-level declaration indexed in the codegraph.
type Symbol struct {
	Name     string
	Kind     string
	Exported bool
	Line     int
}

// Edge is one directed dependency or side-effect fact emitted from a source file.
type Edge struct {
	DstPkg string
	Kind   string
	Label  string
	Weight float64
}

// sideEffectPkgs are the standard import paths whose calls touch the world outside the process.
var sideEffectPkgs = map[string]bool{
	"os": true, "os/exec": true, "net/http": true, "net": true,
	"database/sql": true, "syscall": true, "io/ioutil": true,
}

// GoExtractor extracts Go symbols, internal imports, symbol references, and side-effect calls via go/parser.
type GoExtractor struct{}

// Supports reports whether rel is a non-testdata Go source file.
func (GoExtractor) Supports(rel string) bool {
	return strings.HasSuffix(rel, ".go") && !isTestdataPath(rel)
}

// Extract parses absPath and returns its symbols and dependency edges.
func (GoExtractor) Extract(ctx context.Context, absPath, relPath, module string) (FileFacts, error) {
	if err := ctx.Err(); err != nil {
		return FileFacts{}, err
	}
	fset := token.NewFileSet()
	// Object resolution stays on: importSelector needs Ident.Obj to tell a shadowing local from an import name.
	f, err := parser.ParseFile(fset, absPath, nil, 0)
	if err != nil {
		return FileFacts{}, err
	}
	isTest := strings.HasSuffix(relPath, "_test.go")
	imported, internalLocals, edges := extractImportSpecs(f, module, isTest)
	edges = append(edges, extractBodyEdges(f, relPath, imported, internalLocals, isTest)...)
	return FileFacts{
		Symbols: extractSymbols(fset, f),
		Edges:   dedupEdges(edges),
	}, nil
}

// ModulePath reads the module declaration from repoRoot/go.mod, or "" if absent.
func ModulePath(repoRoot string) string {
	f, err := os.Open(filepath.Join(repoRoot, "go.mod"))
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line, _, _ := strings.Cut(sc.Text(), "//")
		if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "module" {
			return strings.Trim(fields[1], "\"`")
		}
	}
	return ""
}

func extractSymbols(fset *token.FileSet, f *ast.File) []Symbol {
	var out []Symbol
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			out = append(out, Symbol{
				Name: d.Name.Name, Kind: "func", Exported: d.Name.IsExported(), Line: fset.Position(d.Pos()).Line,
			})
		case *ast.GenDecl:
			out = append(out, genDeclSymbols(fset, d)...)
		}
	}
	return out
}

// genDeclSymbols returns the type, const and var names of one top-level declaration, skipping blanks.
func genDeclSymbols(fset *token.FileSet, d *ast.GenDecl) []Symbol {
	kind := "var"
	if d.Tok == token.CONST {
		kind = "const"
	}
	var out []Symbol
	for _, s := range d.Specs {
		var names []*ast.Ident
		specKind := kind
		switch s := s.(type) {
		case *ast.TypeSpec:
			names, specKind = []*ast.Ident{s.Name}, "type"
		case *ast.ValueSpec:
			names = s.Names
		}
		for _, n := range names {
			if n.Name != "_" {
				out = append(out, Symbol{Name: n.Name, Kind: specKind, Exported: n.IsExported(), Line: fset.Position(n.Pos()).Line})
			}
		}
	}
	return out
}

func defaultImportName(imp string) string {
	base := path.Base(imp)
	if isMajorVersionSeg(base) {
		if parent := path.Base(path.Dir(imp)); parent != "." && parent != "/" {
			return parent
		}
	}
	return base
}

func isMajorVersionSeg(seg string) bool {
	if len(seg) < 2 || seg[0] != 'v' || seg[1] < '2' || seg[1] > '9' {
		return false
	}
	for i := 2; i < len(seg); i++ {
		if seg[i] < '0' || seg[i] > '9' {
			return false
		}
	}
	return true
}

func internalImportPkg(imp, module string) (string, bool) {
	if module == "" {
		return "", false
	}
	if imp == module {
		return ".", true
	}
	if rest, ok := strings.CutPrefix(imp, module+"/"); ok {
		return rest, true
	}
	return "", false
}

// extractImportSpecs emits one edge per internal ImportSpec (including multiple blank imports) and maps local aliases.
func extractImportSpecs(f *ast.File, module string, isTest bool) (imported, internalLocals map[string]string, edges []Edge) {
	kind, weight := edgeImport, 3.0
	if isTest {
		kind, weight = edgeTestImp, 1.0
	}
	imported, internalLocals = map[string]string{}, map[string]string{}
	for _, im := range f.Imports {
		imp := strings.Trim(im.Path.Value, "\"`")
		local := defaultImportName(imp)
		if im.Name != nil {
			local = im.Name.Name
		}
		if local != "_" && local != "." {
			imported[local] = imp
		}
		if dstPkg, ok := internalImportPkg(imp, module); ok {
			edges = append(edges, Edge{DstPkg: dstPkg, Kind: kind, Weight: weight})
			if local != "_" && local != "." {
				internalLocals[local] = dstPkg
			}
		}
	}
	return imported, internalLocals, edges
}

// bodyScope is one inspected top-level region: a func body or a package-level var/const initializer list.
type bodyScope struct {
	owner string
	nodes []ast.Node
}

// topLevelScopes returns func bodies and package-level var/const initializers, labeled by func or first spec name.
func topLevelScopes(f *ast.File) []bodyScope {
	var out []bodyScope
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Body != nil {
				out = append(out, bodyScope{owner: d.Name.Name, nodes: []ast.Node{d.Body}})
			}
		case *ast.GenDecl:
			out = append(out, valueScopes(d)...)
		}
	}
	return out
}

// valueScopes returns one scope per initialized var/const spec, labeled by the spec's first name.
func valueScopes(d *ast.GenDecl) []bodyScope {
	if d.Tok != token.VAR && d.Tok != token.CONST {
		return nil
	}
	var out []bodyScope
	for _, s := range d.Specs {
		vs, ok := s.(*ast.ValueSpec)
		if !ok || len(vs.Values) == 0 || len(vs.Names) == 0 {
			continue
		}
		sc := bodyScope{owner: vs.Names[0].Name}
		for _, v := range vs.Values {
			sc.nodes = append(sc.nodes, v)
		}
		out = append(out, sc)
	}
	return out
}

func extractBodyEdges(f *ast.File, relPath string, imported, internalLocals map[string]string, isTest bool) []Edge {
	var out []Edge
	for _, sc := range topLevelScopes(f) {
		for _, node := range sc.nodes {
			ast.Inspect(node, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok && !isTest {
					if local, name := importSelector(call.Fun); sideEffectPkgs[imported[local]] {
						label := "[" + relPath + ":" + sc.owner + "] calls " + imported[local] + "." + name
						out = append(out, Edge{DstPkg: imported[local], Kind: edgeSideEff, Label: label})
					}
				}
				if local, name := importSelector(n); local != "" {
					if dstPkg, ok := internalLocals[local]; ok {
						out = append(out, Edge{DstPkg: dstPkg, Kind: edgeSymRef, Label: name, Weight: 0.5})
					}
				}
				return true
			})
		}
	}
	return out
}

// importSelector returns pkg.Name only for an unresolved (Obj == nil) ident: an import, never a shadowing local.
func importSelector(n ast.Node) (pkg, name string) {
	sel, ok := n.(*ast.SelectorExpr)
	if !ok {
		return "", ""
	}
	if id, ok := sel.X.(*ast.Ident); ok && id.Obj == nil {
		return id.Name, sel.Sel.Name
	}
	return "", ""
}

func dedupEdges(edges []Edge) []Edge {
	if len(edges) < 2 {
		return edges
	}
	slices.SortFunc(edges, func(a, b Edge) int {
		return cmp.Or(strings.Compare(a.Kind, b.Kind), strings.Compare(a.DstPkg, b.DstPkg), strings.Compare(a.Label, b.Label))
	})
	return slices.CompactFunc(edges, func(a, b Edge) bool {
		return a.Kind == b.Kind && a.DstPkg == b.DstPkg && a.Label == b.Label
	})
}
