package textx

import (
	"fmt"
	"go/ast"
	"go/token"
	"strings"
	"unicode/utf8"
)

// QualityHit is one Go source-cap violation reported by CheckGoQuality (Rank 0, stdlib-only).
type QualityHit struct {
	File     string
	Line     int
	EndLine  int
	Rule     string
	Severity string // "MEDIUM" or "LOW"
	Message  string
}

// CheckGoQuality checks the five Go source caps: file length, imports, func length, nesting depth, comment width.
func CheckGoQuality(file string, fset *token.FileSet, f *ast.File, lines int, isTest bool) []QualityHit {
	var hits []QualityHit
	lineCap := 1200
	if isTest {
		lineCap = 1500
	}
	if lines > lineCap {
		hits = append(hits, qualityHit(file, 1, lines, "file_length", "MEDIUM", lines, lineCap))
	}
	if f == nil {
		return hits
	}
	if len(f.Imports) > 25 {
		ln := physicalLine(fset, f.Imports[0].Pos())
		hits = append(hits, qualityHit(file, ln, ln, "import_count", "MEDIUM", len(f.Imports), 25))
	}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		start, end := physicalLine(fset, fn.Pos()), physicalLine(fset, fn.End()-1)
		if end-start+1 > 50 {
			hits = append(hits, qualityHit(file, start, end, "func_length", "MEDIUM", end-start+1, 50))
		}
		if depth := goControlDepth(fn); depth > 4 {
			hits = append(hits, qualityHit(file, start, end, "nesting_depth", "MEDIUM", depth, 4))
		}
	}
	return append(hits, goCommentHits(file, fset, f)...)
}

func qualityHit(file string, start, end int, rule, sev string, val, capVal int) QualityHit {
	return QualityHit{
		File: file, Line: start, EndLine: end, Rule: rule, Severity: sev,
		Message: fmt.Sprintf("%s: %d exceeds %d", rule, val, capVal),
	}
}

func physicalLine(fset *token.FileSet, pos token.Pos) int {
	// Physical positions ignore //line directives so line numbers match the actual source file.
	return fset.PositionFor(pos, false).Line
}

func goControlDepth(n ast.Node) int {
	depth, maxDepth := 0, 0
	var stack []bool
	// An `else if` continues its parent chain at the same depth rather than adding a nested level.
	chained := make(map[ast.Node]bool)
	ast.Inspect(n, func(n ast.Node) bool {
		if n == nil {
			if stack[len(stack)-1] {
				depth--
			}
			stack = stack[:len(stack)-1]
			return true
		}
		control := false
		if stmt, ok := n.(*ast.IfStmt); ok && stmt.Else != nil {
			chained[stmt.Else] = true
		}
		switch n.(type) {
		case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
			if chained[n] {
				break
			}
			control = true
			depth++
			maxDepth = max(maxDepth, depth)
		}
		stack = append(stack, control)
		return true
	})
	return maxDepth
}

func goCommentHits(file string, fset *token.FileSet, f *ast.File) []QualityHit {
	var hits []QualityHit
	for _, group := range f.Comments {
		for _, c := range group.List {
			text := c.Text
			if !strings.HasPrefix(text, "//") || utf8.RuneCountInString(text) <= 120 ||
				strings.HasPrefix(text, "//go:") || strings.HasPrefix(text, "// Code generated") ||
				strings.Contains(text, "://") {
				continue
			}
			ln := physicalLine(fset, c.Pos())
			hits = append(hits, qualityHit(file, ln, ln, "comment_length", "LOW", utf8.RuneCountInString(text), 120))
		}
	}
	return hits
}
