package extract

import (
	"fmt"
	"go/ast"
	"go/token"
	"strings"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/status"
)

func AnalyzeGoQuality(rel string, fset *token.FileSet, f *ast.File, lines int, isTest bool) []graph.QualityFinding {
	var findings []graph.QualityFinding
	cap := 1200
	if isTest {
		cap = 1500
	}
	if lines > cap {
		findings = append(findings, qualityFinding(rel, 1, lines, "file_length", lines, cap))
	}
	if f == nil {
		return findings
	}
	if len(f.Imports) > 25 {
		line := sourceLine(fset, f.Imports[0].Pos())
		findings = append(findings, qualityFinding(rel, line, line, "import_count", len(f.Imports), 25))
	}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		start, end := sourceLine(fset, fn.Pos()), sourceEnd(fset, fn)
		if end-start+1 > 50 {
			findings = append(findings, qualityFinding(rel, start, end, "func_length", end-start+1, 50))
		}
		if depth := controlDepth(fn); depth > 4 {
			findings = append(findings, qualityFinding(rel, start, end, "nesting_depth", depth, 4))
		}
	}
	return append(findings, commentFindings(rel, fset, f)...)
}

func qualityFinding(rel string, start, end int, rule string, value, cap int) graph.QualityFinding {
	return graph.QualityFinding{File: rel, Line: start, EndLine: end, Rule: rule, Severity: status.SeverityMedium,
		Message: fmt.Sprintf("%s: %d exceeds %d", rule, value, cap)}
}

func controlDepth(n ast.Node) int {
	depth, maxDepth := 0, 0
	var stack []bool
	// An `else if` continues its parent's chain at the same depth, so it never counts as a nested level.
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

func commentFindings(rel string, fset *token.FileSet, f *ast.File) []graph.QualityFinding {
	var findings []graph.QualityFinding
	for _, group := range f.Comments {
		for _, comment := range group.List {
			text := comment.Text
			if !wideComment(text) {
				continue
			}
			line := sourceLine(fset, comment.Pos())
			finding := qualityFinding(rel, line, line, "comment_length", utf8.RuneCountInString(text), 120)
			finding.Severity = status.SeverityLow
			findings = append(findings, finding)
		}
	}
	return findings
}

func wideComment(text string) bool {
	return strings.HasPrefix(text, "//") && utf8.RuneCountInString(text) > 120 &&
		!strings.HasPrefix(text, "//go:") && !strings.HasPrefix(text, "// Code generated") &&
		!strings.Contains(text, "://")
}

func sourceLine(fset *token.FileSet, pos token.Pos) int {
	// Physical positions must not be rewritten by //line directives: chunks slice the actual source file.
	return fset.PositionFor(pos, false).Line
}

func sourceEnd(fset *token.FileSet, n ast.Node) int {
	return sourceLine(fset, n.End()-1)
}
