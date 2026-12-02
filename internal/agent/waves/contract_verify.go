package waves

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// ContractFinding is one deterministic verification defect in a SubtreeContract or its rendered Markdown file.
type ContractFinding struct {
	Path   string `json:"path"`             // contract or Markdown path (repo-relative)
	Rule   string `json:"rule"`             // citation-missing | symbol-missing | link-broken | shape | test-target
	Target string `json:"target,omitempty"` // offending [file:symbol], link target, or test command
	Msg    string `json:"msg"`
}

var (
	citeRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\[([A-Za-z0-9_./-]+):([A-Za-z0-9_.*]+)\]`) })
	linkRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\[[^\]]+\]\(([^)]+)\)`) })
)

// VerifyContracts deterministically checks citations, relative links, Markdown shape, and test targets on disk.
func VerifyContracts(root string, idx wire.SubtreeIndex, targetFile string) []ContractFinding {
	if targetFile == "" {
		targetFile = "README.md"
	}
	entries := toSubtreeEntries(idx)
	var out []ContractFinding
	for i, c := range idx.SubtreeIndex {
		out = append(out, verifyCitations(root, c)...)
		mdRel := contractMDPath(c.Path, targetFile)
		body, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(mdRel)))
		if err != nil {
			continue
		}
		text := string(body)
		kind, _ := assets.ClassifyContract(entries[i], entries, ".")
		out = append(out, verifyRelativeLinks(root, mdRel, text)...)
		out = append(out, verifyMarkdownShape(mdRel, body, kind != assets.ContractPeanut)...)
		out = append(out, verifyTestTargets(root, mdRel, text)...)
	}
	return out
}

func toSubtreeEntries(idx wire.SubtreeIndex) []assets.SubtreeEntry {
	out := make([]assets.SubtreeEntry, len(idx.SubtreeIndex))
	for i, c := range idx.SubtreeIndex {
		out[i] = assets.SubtreeEntry{
			Path: c.Path, Summary: c.Summary, Interface: c.Interface,
			Invariants: c.Invariants, SideEffects: c.SideEffects, KeyFiles: c.KeyFiles,
			Placeholder: c.Summary == wire.SubtreeFailedSummary,
		}
	}
	return out
}

func contractMDPath(p, targetFile string) string {
	clean := path.Clean(filepath.ToSlash(strings.TrimPrefix(p, "./")))
	if clean == "." || clean == "" {
		return targetFile
	}
	if strings.HasSuffix(clean, ".md") {
		return clean
	}
	return path.Join(clean, targetFile)
}

func verifyCitations(root string, c wire.SubtreeContract) []ContractFinding {
	var out []ContractFinding
	for _, list := range [][]string{c.Interface, c.Invariants, c.SideEffects} {
		for _, item := range list {
			trimmed := strings.TrimSpace(item)
			if trimmed == "" || strings.EqualFold(strings.TrimSuffix(trimmed, "."), "none") || trimmed == wire.SubtreeScoutPending {
				continue
			}
			ms := citeRE().FindAllStringSubmatch(trimmed, -1)
			if len(ms) == 0 {
				out = append(out, ContractFinding{Path: c.Path, Rule: "citation-missing", Target: trimmed,
					Msg: "entry lacks verified [file:symbol] citation"})
				continue
			}
			for _, m := range ms {
				if f := checkSymbolOnDisk(root, c.Path, m[1], m[2]); f != nil {
					out = append(out, *f)
				}
			}
		}
	}
	return out
}

func checkSymbolOnDisk(root, pkgPath, fileRef, sym string) *ContractFinding {
	abs := resolveCitedFile(root, pkgPath, fileRef)
	if abs == "" {
		return &ContractFinding{Path: pkgPath, Rule: "symbol-missing", Target: fileRef + ":" + sym,
			Msg: "cited file does not exist on disk"}
	}
	if strings.HasSuffix(abs, ".go") {
		if !goFileHasSymbol(abs, sym) {
			return &ContractFinding{Path: pkgPath, Rule: "symbol-missing", Target: fileRef + ":" + sym,
				Msg: "cited Go symbol not found in file"}
		}
		return nil
	}
	b, err := os.ReadFile(abs)
	if err != nil || !strings.Contains(string(b), strings.TrimPrefix(sym, "--")) {
		return &ContractFinding{Path: pkgPath, Rule: "symbol-missing", Target: fileRef + ":" + sym,
			Msg: "cited symbol not found in file"}
	}
	return nil
}

func resolveCitedFile(root, pkgPath, fileRef string) string {
	for _, cand := range []string{
		filepath.Join(root, filepath.FromSlash(fileRef)),
		filepath.Join(root, filepath.FromSlash(pkgPath), filepath.FromSlash(fileRef)),
	} {
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
	}
	return ""
}

func goFileHasSymbol(abs, sym string) bool {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, abs, nil, 0)
	if err != nil {
		return false
	}
	sym = strings.TrimPrefix(sym, "*")
	wantRecv, wantName, hasDot := strings.Cut(sym, ".")
	if !hasDot {
		wantRecv, wantName = "", sym
	}
	for _, decl := range f.Decls {
		if declMatches(decl, wantRecv, wantName) {
			return true
		}
	}
	return false
}

func declMatches(decl ast.Decl, wantRecv, wantName string) bool {
	switch d := decl.(type) {
	case *ast.FuncDecl:
		if d.Name.Name != wantName {
			return false
		}
		return wantRecv == "" || recvTypeName(d.Recv) == wantRecv
	case *ast.GenDecl:
		for _, spec := range d.Specs {
			if specMatches(spec, wantName) || typeHasMember(spec, wantRecv, wantName) {
				return true
			}
		}
	}
	return false
}

// typeHasMember reports a struct field or interface method named member on the type spec named typ.
func typeHasMember(spec ast.Spec, typ, member string) bool {
	ts, ok := spec.(*ast.TypeSpec)
	if !ok || typ == "" || ts.Name.Name != typ {
		return false
	}
	var fields *ast.FieldList
	switch t := ts.Type.(type) {
	case *ast.StructType:
		fields = t.Fields
	case *ast.InterfaceType:
		fields = t.Methods
	}
	if fields == nil {
		return false
	}
	return slices.ContainsFunc(fields.List, func(f *ast.Field) bool {
		if _, isStruct := ts.Type.(*ast.StructType); isStruct && len(f.Names) == 0 { // embedded field: named after its type
			return embeddedName(f.Type) == member
		}
		return slices.ContainsFunc(f.Names, func(n *ast.Ident) bool { return n.Name == member })
	})
}

// embeddedName is the field name an embedded type expression declares: T, *T, pkg.T and T[P] all name T.
func embeddedName(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.SelectorExpr:
		return t.Sel.Name
	case *ast.StarExpr:
		return embeddedName(t.X)
	case *ast.IndexExpr:
		return embeddedName(t.X)
	case *ast.IndexListExpr:
		return embeddedName(t.X)
	}
	return ""
}

func recvTypeName(fl *ast.FieldList) string {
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

func specMatches(spec ast.Spec, want string) bool {
	switch s := spec.(type) {
	case *ast.TypeSpec:
		return s.Name.Name == want
	case *ast.ValueSpec:
		for _, n := range s.Names {
			if n.Name == want {
				return true
			}
		}
	}
	return false
}

func verifyRelativeLinks(root, mdRel, body string) []ContractFinding {
	var out []ContractFinding
	fenced := false
	dir := filepath.Join(root, filepath.Dir(filepath.FromSlash(mdRel)))
	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fenced = !fenced
			continue
		}
		if fenced {
			continue
		}
		for _, m := range linkRE().FindAllStringSubmatch(line, -1) {
			target, _, _ := strings.Cut(strings.TrimSpace(m[1]), "#")
			if target == "" || strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") {
				continue
			}
			resolved := filepath.Clean(filepath.Join(dir, filepath.FromSlash(target)))
			if !paths.Within(resolved, root) {
				out = append(out, ContractFinding{Path: mdRel, Rule: "link-broken", Target: m[1], Msg: "link escapes repository root"})
			} else if _, err := os.Stat(resolved); err != nil {
				out = append(out, ContractFinding{Path: mdRel, Rule: "link-broken", Target: m[1], Msg: "relative link target missing on disk"})
			}
		}
	}
	return out
}

func verifyMarkdownShape(mdRel string, body []byte, isGrouping bool) []ContractFinding {
	if isGrouping {
		if !strings.Contains(string(body), "## Child Contracts") && !strings.Contains(string(body), "## Subtree Index") {
			return []ContractFinding{{Path: mdRel, Rule: "shape", Msg: "grouping blueprint missing ## Child Contracts heading"}}
		}
		return nil
	}
	shape, ok := assets.ShapeByID("contract")
	if !ok {
		return nil
	}
	var out []ContractFinding
	for _, f := range shape.Validate(mdRel, body) {
		out = append(out, ContractFinding{Path: mdRel, Rule: "shape", Msg: f.Msg})
	}
	return out
}

func verifyTestTargets(root, mdRel, body string) []ContractFinding {
	var out []ContractFinding
	inVerify := false
	for line := range strings.SplitSeq(body, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "## ") {
			inVerify = strings.EqualFold(trim, "## Verification")
			continue
		}
		if !inVerify {
			continue
		}
		out = append(out, checkVerifyLine(root, mdRel, trim)...)
	}
	return out
}

func checkVerifyLine(root, mdRel, line string) []ContractFinding {
	var out []ContractFinding
	for tok := range strings.FieldsSeq(strings.NewReplacer("`", " ", ",", " ").Replace(line)) {
		if f := checkTargetToken(root, mdRel, tok); f != nil {
			out = append(out, *f)
		}
	}
	return out
}

func checkTargetToken(root, mdRel, tok string) *ContractFinding {
	if strings.HasPrefix(tok, "//") {
		return checkBazelTarget(root, mdRel, tok)
	}
	if strings.HasPrefix(tok, "./") && !strings.HasSuffix(tok, ".md") {
		return checkGoTarget(root, mdRel, tok)
	}
	return nil
}

func checkBazelTarget(root, mdRel, tok string) *ContractFinding {
	if strings.Contains(tok, ":...") {
		return &ContractFinding{Path: mdRel, Rule: "test-target", Target: tok,
			Msg: "invalid Bazel target syntax (use //pkg/... or //pkg:all)"}
	}
	pkg := strings.TrimPrefix(strings.TrimSuffix(strings.Split(tok, ":")[0], "/..."), "//")
	if pkg != "" && pkg != "..." && !paths.IsDir(filepath.Join(root, filepath.FromSlash(pkg))) {
		return &ContractFinding{Path: mdRel, Rule: "test-target", Target: tok, Msg: "Bazel target directory missing"}
	}
	return nil
}

func checkGoTarget(root, mdRel, tok string) *ContractFinding {
	pkg := strings.TrimSuffix(strings.TrimPrefix(tok, "./"), "/...")
	if pkg != "" && pkg != "..." && !paths.IsDir(filepath.Join(root, filepath.FromSlash(pkg))) {
		return &ContractFinding{Path: mdRel, Rule: "test-target", Target: tok, Msg: "Go test target directory missing"}
	}
	return nil
}
