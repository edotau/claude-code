package extract

import (
	"go/ast"
	"go/token"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// AnalyzeGoQuality runs the shared Go 5-cap checks and maps hits onto graph.QualityFinding.
func AnalyzeGoQuality(rel string, fset *token.FileSet, f *ast.File, lines int, isTest bool) []graph.QualityFinding {
	hits := textx.CheckGoQuality(rel, fset, f, lines, isTest)
	if len(hits) == 0 {
		return nil
	}
	out := make([]graph.QualityFinding, len(hits))
	for i, h := range hits {
		out[i] = graph.QualityFinding{
			File: h.File, Line: h.Line, EndLine: h.EndLine,
			Rule: h.Rule, Severity: status.Severity(h.Severity), Message: h.Message,
		}
	}
	return out
}

// sourceLine is the physical line of pos, ignoring //line directives because chunks slice the real file.
func sourceLine(fset *token.FileSet, pos token.Pos) int {
	return fset.PositionFor(pos, false).Line
}

func sourceEnd(fset *token.FileSet, n ast.Node) int {
	return sourceLine(fset, n.End()-1)
}
