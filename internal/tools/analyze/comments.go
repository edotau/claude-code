package analyze

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
)

const maxDocCommentRunes = 120

// CommentPlacement classifies where a comment or docstring sits in a source file.
type CommentPlacement string

const (
	PlacementFileHeader CommentPlacement = "file_header"
	PlacementDeclDoc    CommentPlacement = "decl_doc"
	PlacementInline     CommentPlacement = "inline_body"
	PlacementTrailing   CommentPlacement = "trailing"
	PlacementMultiline  CommentPlacement = "multiline_doc"
	PlacementDirective  CommentPlacement = "directive"
)

// CommentViolationKind names the comment-policy rule a span violates, or empty when compliant.
type CommentViolationKind string

const (
	ViolationNone      CommentViolationKind = ""
	ViolationOver120   CommentViolationKind = "over_120"
	ViolationMultiline CommentViolationKind = "multiline"
	ViolationStray     CommentViolationKind = "inline_or_trailing"
	ViolationPyDoc     CommentViolationKind = "unstructured_py_doc"
)

// CommentSpan records one comment or docstring range and its compliance status.
type CommentSpan struct {
	File      string               `json:"file"`
	StartLine int                  `json:"start_line"`
	EndLine   int                  `json:"end_line"`
	Lang      string               `json:"lang"`
	Symbol    string               `json:"symbol"`
	Placement CommentPlacement     `json:"placement"`
	Violation CommentViolationKind `json:"violation"`
	Text      string               `json:"text"`
}

// CommentScanOptions selects the repository root and target files or directories to scan.
type CommentScanOptions struct {
	Root  string
	Paths []string
}

// CommentScanReport summarizes comment compliance and violations across scanned files.
type CommentScanReport struct {
	FilesScanned   int           `json:"files_scanned"`
	DirtyFiles     []string      `json:"dirty_files"`
	CleanFiles     int           `json:"clean_files"`
	TotalSpans     int           `json:"total_spans"`
	ViolationCount int           `json:"violation_count"`
	Passed         bool          `json:"passed"`
	Violations     []CommentSpan `json:"violations"`
	Spans          []CommentSpan `json:"spans"`
}

var (
	commentDirectiveRe = textx.LazyRegexp(`^(//go:|//\s*Code generated .* DO NOT EDIT\.|//\s*\+build|//nolint|//lint:|//export |//line |//\s*(Output|Unordered output):|///\s*<|//\s*(eslint|@ts-|prettier-ignore|biome-ignore|istanbul|c8 )|/\*\s*(eslint|istanbul|c8 |prettier-ignore)|#!|#\s*-\*-|#\s*(noqa|type:|pylint:|pyright:|mypy:|fmt:|isort:|ruff:|pragma|shellcheck|yaml-language-server|syntax=|escape=|check=|cython:)|--\s*(name|migrate):)`)
	cLikeDeclRe        = textx.LazyRegexp(`^((export|default|declare|abstract|async|public|private|protected|static|final|unsafe|pub(\([\w:]+\))?)\s+)*(function|class|interface|type|enum|const|let|var|struct|union|impl|fn|trait|mod|namespace|module|object|fun|func|record|typedef|import)\b`)
	cMethodDeclRe      = textx.LazyRegexp(`^\s+([\w<>\[\],.?]+\s+)*[A-Za-z_$][\w$]*\s*(<[^>]*>)?\([^;]*\)[^;=]*\{\s*$`)
	shDeclRe           = textx.LazyRegexp(`^(function\s+[\w:-]+|[A-Za-z_][\w:-]*\s*\(\s*\))`)
	makeDeclRe         = textx.LazyRegexp(`^([^\s#=:][^#=:]*::?([^=]|$)|[A-Za-z_][\w.-]*\s*[?:+!]?=|(define|include|-include|ifeq|ifneq|ifdef|ifndef|export)\b)`)
	yamlDeclRe         = textx.LazyRegexp(`^([A-Za-z0-9_"'.$-][^:#]*:(\s|$)|---|- )`)
	tomlDeclRe         = textx.LazyRegexp(`^(\[|[A-Za-z0-9_"'.-]+\s*=)`)
	controlLineRe      = textx.LazyRegexp(`^\s*(if|else|for|while|switch|catch|with|do|try|return)\b`)
)

// ScanComments inspects target code files and classifies every comment and docstring span.
func ScanComments(ctx context.Context, opts CommentScanOptions) (CommentScanReport, error) {
	root := paths.RepoRootOrDir(opts.Root)
	files, err := collectCommentFiles(root, opts.Paths)
	if err != nil {
		return CommentScanReport{}, err
	}
	rep := CommentScanReport{
		DirtyFiles: []string{},
		Violations: []CommentSpan{},
		Spans:      []CommentSpan{},
	}
	dirtySet := map[string]bool{}
	for _, rel := range files {
		if ctx.Err() != nil {
			return rep, ctx.Err()
		}
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			continue
		}
		rep.FilesScanned++
		spans := scanFileComments(rel, raw)
		fileDirty := false
		for _, sp := range spans {
			rep.Spans = append(rep.Spans, sp)
			if sp.Violation != ViolationNone {
				rep.Violations = append(rep.Violations, sp)
				fileDirty = true
			}
		}
		if fileDirty {
			dirtySet[rel] = true
		} else {
			rep.CleanFiles++
		}
	}
	for f := range dirtySet {
		rep.DirtyFiles = append(rep.DirtyFiles, f)
	}
	sort.Strings(rep.DirtyFiles)
	rep.TotalSpans = len(rep.Spans)
	rep.ViolationCount = len(rep.Violations)
	rep.Passed = rep.ViolationCount == 0
	return rep, nil
}

// CheckComments runs ScanComments and omits compliant spans so callers receive violations only.
func CheckComments(ctx context.Context, opts CommentScanOptions) (CommentScanReport, error) {
	rep, err := ScanComments(ctx, opts)
	if err != nil {
		return CommentScanReport{}, err
	}
	rep.Spans = []CommentSpan{}
	return rep, nil
}

func collectCommentFiles(root string, rawPaths []string) ([]string, error) {
	inputs := splitTargetList(rawPaths)
	if len(inputs) == 0 {
		inputs = []string{"."}
	}
	seen := map[string]bool{}
	for _, p := range inputs {
		abs := p
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(root, filepath.FromSlash(p))
		}
		info, err := os.Stat(abs)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			addCommentFile(root, abs, seen)
			continue
		}
		_ = filepath.WalkDir(abs, func(cur string, d fs.DirEntry, werr error) error {
			if werr != nil {
				return nil
			}
			if d.IsDir() {
				if skipCommentDir(d.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			addCommentFile(root, cur, seen)
			return nil
		})
	}
	out := make([]string, 0, len(seen))
	for rel := range seen {
		out = append(out, rel)
	}
	sort.Strings(out)
	return out, nil
}

func skipCommentDir(name string) bool {
	if strings.HasPrefix(name, ".") && name != "." {
		return true
	}
	switch name {
	case "vendor", "node_modules", "testdata", "state", "memory", "plans", "docs", "skills", "agents", "rules", "bin":
		return true
	default:
		return false
	}
}

func addCommentFile(root, abs string, seen map[string]bool) {
	rel, err := filepath.Rel(root, abs)
	if err != nil || strings.HasPrefix(rel, "..") {
		return
	}
	slash := filepath.ToSlash(rel)
	if strings.Contains(slash, "/testdata/") || strings.HasSuffix(slash, ".pb.go") || strings.HasSuffix(slash, "_gen.go") {
		return
	}
	if commentLangFor(slash) != "" {
		seen[slash] = true
	}
}

func commentLangFor(rel string) string {
	base := filepath.Base(rel)
	if base == "Makefile" || base == "GNUmakefile" || base == "makefile" {
		return "make"
	}
	switch strings.ToLower(filepath.Ext(base)) {
	case ".go":
		return "go"
	case ".py":
		return "python"
	case ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs":
		return "typescript"
	case ".rs":
		return "rust"
	case ".sh", ".bash":
		return "shell"
	case ".yaml", ".yml":
		return "yaml"
	case ".toml":
		return "toml"
	default:
		return ""
	}
}

func scanFileComments(rel string, src []byte) []CommentSpan {
	lang := commentLangFor(rel)
	switch lang {
	case "go":
		return scanGoComments(rel, src)
	case "python":
		return scanPythonComments(rel, src)
	case "":
		return nil
	default:
		return scanLineStyleComments(rel, lang, src)
	}
}

type goDeclInfo struct {
	line   int
	symbol string
	isPkg  bool
}

type goScopeSpan struct {
	start  int
	end    int
	symbol string
}

func scanGoComments(rel string, src []byte) []CommentSpan {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, rel, src, parser.ParseComments)
	if err != nil {
		return scanLineStyleComments(rel, "go", src)
	}
	pkgDir := filepath.ToSlash(filepath.Dir(rel))
	decls, scopes := indexGoDecls(fset, file, pkgDir)
	lines := strings.Split(string(src), "\n")
	out := make([]CommentSpan, 0, len(file.Comments))
	for _, cg := range file.Comments {
		out = append(out, classifyGoCommentGroup(fset, rel, pkgDir, lines, cg, decls, scopes))
	}
	return out
}

func indexGoDecls(fset *token.FileSet, file *ast.File, pkgDir string) (map[int]goDeclInfo, []goScopeSpan) {
	decls := map[int]goDeclInfo{}
	pkgLine := fset.Position(file.Package).Line
	decls[pkgLine] = goDeclInfo{line: pkgLine, symbol: "pkg:" + pkgDir, isPkg: true}
	var scopes []goScopeSpan
	for _, d := range file.Decls {
		start := fset.Position(d.Pos()).Line
		end := fset.Position(d.End()).Line
		sym := goDeclSymbol(pkgDir, d)
		decls[start] = goDeclInfo{line: start, symbol: sym}
		scopes = append(scopes, goScopeSpan{start: start, end: end, symbol: sym})
	}
	return decls, scopes
}

func goDeclSymbol(pkgDir string, d ast.Decl) string {
	switch decl := d.(type) {
	case *ast.FuncDecl:
		if decl.Recv != nil && len(decl.Recv.List) > 0 {
			return fmtSym(pkgDir, exprTypeName(decl.Recv.List[0].Type)+"."+decl.Name.Name)
		}
		return fmtSym(pkgDir, decl.Name.Name)
	case *ast.GenDecl:
		if len(decl.Specs) > 0 {
			if name := specPrimaryName(decl.Specs[0]); name != "" {
				return fmtSym(pkgDir, name)
			}
		}
	}
	return "pkg:" + pkgDir
}

func fmtSym(pkgDir, name string) string {
	if pkgDir == "." || pkgDir == "" {
		return "sym:" + name
	}
	return "sym:" + pkgDir + "." + name
}

func exprTypeName(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return exprTypeName(t.X)
	case *ast.IndexExpr:
		return exprTypeName(t.X)
	case *ast.IndexListExpr:
		return exprTypeName(t.X)
	default:
		return ""
	}
}

func specPrimaryName(s ast.Spec) string {
	switch sp := s.(type) {
	case *ast.TypeSpec:
		return sp.Name.Name
	case *ast.ValueSpec:
		if len(sp.Names) > 0 {
			return sp.Names[0].Name
		}
	}
	return ""
}

func classifyGoCommentGroup(
	fset *token.FileSet, rel, pkgDir string, lines []string,
	cg *ast.CommentGroup, decls map[int]goDeclInfo, scopes []goScopeSpan,
) CommentSpan {
	start := fset.Position(cg.Pos()).Line
	end := fset.Position(cg.End()).Line
	rawText := strings.TrimSpace(cg.Text())
	firstLine := ""
	if start >= 1 && start <= len(lines) {
		firstLine = strings.TrimSpace(lines[start-1])
	}
	span := CommentSpan{
		File: rel, StartLine: start, EndLine: end, Lang: "go",
		Symbol: enclosingGoSymbol(pkgDir, start, scopes), Text: compactSpanText(rawText),
	}
	if len(cg.List) == 1 && commentDirectiveRe().MatchString(strings.TrimSpace(cg.List[0].Text)) {
		span.Placement = PlacementDirective
		return span
	}
	if start >= 1 && start <= len(lines) && hasCodeBeforeGoComment(lines[start-1], cg.List[0].Text) {
		span.Placement, span.Violation = PlacementTrailing, ViolationStray
		return span
	}
	doc := goDocLines(cg.List)
	if fset.Position(doc[len(doc)-1].End()).Line > start || len(doc) > 1 {
		span.Placement, span.Violation = PlacementMultiline, ViolationMultiline
		if d, ok := decls[end+1]; ok {
			span.Symbol = d.symbol
		}
		return span
	}
	if d, ok := decls[end+1]; ok {
		span.Symbol = d.symbol
		if d.isPkg {
			span.Placement = PlacementFileHeader
		} else {
			span.Placement = PlacementDeclDoc
		}
		if utf8.RuneCountInString(firstLine) > maxDocCommentRunes {
			span.Violation = ViolationOver120
		}
		return span
	}
	span.Placement, span.Violation = PlacementInline, ViolationStray
	return span
}

// goDocLines drops a group's trailing directives and the bare `//` gofmt writes before them.
func goDocLines(list []*ast.Comment) []*ast.Comment {
	n := len(list)
	for n > 1 && commentDirectiveRe().MatchString(strings.TrimSpace(list[n-1].Text)) {
		n--
	}
	for n > 1 && n < len(list) && strings.TrimSpace(list[n-1].Text) == "//" {
		n--
	}
	return list[:n]
}

func enclosingGoSymbol(pkgDir string, line int, scopes []goScopeSpan) string {
	for _, sc := range scopes {
		if line >= sc.start && line <= sc.end {
			return sc.symbol
		}
	}
	return "pkg:" + pkgDir
}

func hasCodeBeforeGoComment(line, commentText string) bool {
	idx := strings.Index(line, commentText)
	if idx <= 0 {
		return false
	}
	return strings.TrimSpace(line[:idx]) != ""
}

func scanLineStyleComments(rel, lang string, src []byte) []CommentSpan {
	lines := strings.Split(string(src), "\n")
	marker, declRe := lineStyleSpec(lang)
	var out []CommentSpan
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, marker) {
			if commentDirectiveRe().MatchString(t) {
				out = append(out, CommentSpan{File: rel, StartLine: i + 1, EndLine: i + 1, Lang: lang, Placement: PlacementDirective, Text: compactSpanText(t)})
				continue
			}
			prevIsComment := i > 0 && strings.HasPrefix(strings.TrimSpace(lines[i-1]), marker) && !commentDirectiveRe().MatchString(strings.TrimSpace(lines[i-1]))
			nextIsDecl := i+1 < len(lines) && !controlLineRe().MatchString(lines[i+1]) && matchesAnyRe(lines[i+1], declRe)
			sp := CommentSpan{File: rel, StartLine: i + 1, EndLine: i + 1, Lang: lang, Symbol: "file:" + rel, Text: compactSpanText(t)}
			switch {
			case prevIsComment:
				sp.Placement, sp.Violation = PlacementMultiline, ViolationMultiline
			case nextIsDecl:
				sp.Placement = PlacementDeclDoc
				if utf8.RuneCountInString(t) > maxDocCommentRunes {
					sp.Violation = ViolationOver120
				}
			default:
				sp.Placement, sp.Violation = PlacementInline, ViolationStray
			}
			out = append(out, sp)
		} else if idx := trailingMarkerIdx(t, marker); idx > 0 {
			tail := strings.TrimSpace(t[idx:])
			if !commentDirectiveRe().MatchString(tail) {
				out = append(out, CommentSpan{File: rel, StartLine: i + 1, EndLine: i + 1, Lang: lang, Symbol: "file:" + rel, Placement: PlacementTrailing, Violation: ViolationStray, Text: compactSpanText(tail)})
			}
		}
	}
	return out
}

func lineStyleSpec(lang string) (string, []textx.Pattern) {
	switch lang {
	case "shell":
		return "#", []textx.Pattern{shDeclRe}
	case "make":
		return "#", []textx.Pattern{makeDeclRe}
	case "yaml":
		return "#", []textx.Pattern{yamlDeclRe}
	case "toml":
		return "#", []textx.Pattern{tomlDeclRe}
	default:
		return "//", []textx.Pattern{cLikeDeclRe, cMethodDeclRe}
	}
}

func matchesAnyRe(line string, res []textx.Pattern) bool {
	return slices.ContainsFunc(res, func(r textx.Pattern) bool { return r().MatchString(line) })
}

func trailingMarkerIdx(t, marker string) int {
	var quote byte
	for j := 0; j < len(t); j++ {
		c := t[j]
		if quote != 0 {
			if c == '\\' && quote != '`' {
				j++
			} else if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' || c == '`' {
			quote = c
			continue
		}
		if j > 0 && (t[j-1] == ' ' || t[j-1] == '\t') && strings.HasPrefix(t[j:], marker) {
			return j
		}
	}
	return 0
}

func compactSpanText(raw string) string {
	one := strings.Join(strings.Fields(raw), " ")
	if len(one) > 160 {
		return one[:157] + "..."
	}
	return one
}
