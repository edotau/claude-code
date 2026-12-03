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
	f, err := parser.ParseFile(fset, absPath, nil, parser.SkipObjectResolution)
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
			for _, s := range d.Specs {
				if t, ok := s.(*ast.TypeSpec); ok {
					out = append(out, Symbol{
						Name: t.Name.Name, Kind: "type", Exported: t.Name.IsExported(), Line: fset.Position(t.Pos()).Line,
					})
				}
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

func extractBodyEdges(f *ast.File, relPath string, imported, internalLocals map[string]string, isTest bool) []Edge {
	var out []Edge
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			local, name := selectorCall(n)
			if local == "" {
				return true
			}
			if !isTest && sideEffectPkgs[imported[local]] {
				label := "[" + relPath + ":" + fn.Name.Name + "] calls " + imported[local] + "." + name
				out = append(out, Edge{DstPkg: imported[local], Kind: edgeSideEff, Label: label})
			}
			if dstPkg, ok := internalLocals[local]; ok {
				out = append(out, Edge{DstPkg: dstPkg, Kind: edgeSymRef, Label: name, Weight: 0.5})
			}
			return true
		})
	}
	return out
}

func selectorCall(n ast.Node) (pkg, name string) {
	call, ok := n.(*ast.CallExpr)
	if !ok {
		return "", ""
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return "", ""
	}
	if id, ok := sel.X.(*ast.Ident); ok {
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
