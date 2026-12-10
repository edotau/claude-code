package serve

import (
	"fmt"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
)

// MaxTextRows caps the text rendering; the structured result still carries every row the query returned.
const MaxTextRows = 200

// rows collects body lines up to MaxTextRows and counts the ones it drops.
type rows struct {
	lines []string
	cut   int
}

func (r *rows) add(format string, args ...any) {
	if len(r.lines) >= MaxTextRows {
		r.cut++
		return
	}
	r.lines = append(r.lines, fmt.Sprintf(format, args...))
}

// Format renders a Result as concise text: a snapshot line, at most MaxTextRows body rows, then more/unresolved hints.
func Format(res graph.Result) string {
	var r rows
	formatNodes(&r, res.Nodes)
	formatHits(&r, res.Op, res.Hits)
	formatPkgEdges(&r, res.PkgEdges)
	formatCycles(&r, res)
	formatCheck(&r, res.Check)
	formatView(&r, res.View)
	formatSplit(&r, res.Split)
	formatChunks(&r, res.Chunks)
	formatSlices(&r, res.Slices)
	if len(r.lines) == 0 && r.cut == 0 {
		r.add("no rows")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s\n", opName(res.Op), snapshotLine(res.Snapshot))
	for _, l := range r.lines {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	writeFooter(&b, res, r.cut)
	return b.String()
}

func opName(op graph.Op) string {
	if op == "" {
		return "result"
	}
	return string(op)
}

func snapshotLine(s graph.Snapshot) string {
	line := fmt.Sprintf("%d files, %d packages, %d symbols, %d edges", s.Files, s.Packages, s.Symbols, s.Edges)
	if s.StalePackages > 0 {
		line += fmt.Sprintf(", %d stale packages (typed edges older than files)", s.StalePackages)
	}
	if s.Truncated {
		line += ", index truncated"
	}
	return line
}

// writeFooter tells the agent when to narrow: rows cut from the text, rows cut by the query limit, unmatched targets.
func writeFooter(b *strings.Builder, res graph.Result, cut int) {
	if cut > 0 {
		fmt.Fprintf(b, "... %d more rows in structured content, not shown as text\n", cut)
	}
	if res.More > 0 {
		fmt.Fprintf(b, "more: %d rows cut by the limit; narrow the targets or raise limit\n", res.More)
	}
	for _, u := range res.Unresolved {
		fmt.Fprintf(b, "unresolved: %s\n", u)
	}
	for _, n := range res.Notes {
		fmt.Fprintf(b, "note: %s\n", n)
	}
}

func formatNodes(r *rows, nodes []graph.Node) {
	for _, n := range nodes {
		r.add("%s  %s  %s", n.ID, nodeKind(n), nodeSite(n))
	}
}

func nodeKind(n graph.Node) string {
	if n.SymKind != "" {
		return string(n.SymKind)
	}
	return string(n.Kind)
}

func nodeSite(n graph.Node) string {
	switch {
	case n.File != "" && n.EndLine > n.Line:
		return fmt.Sprintf("%s:%d-%d", n.File, n.Line, n.EndLine)
	case n.File != "" && n.Line > 0:
		return fmt.Sprintf("%s:%d", n.File, n.Line)
	case n.File != "":
		return n.File
	}
	return n.Path
}

// formatHits orders impact hits by depth so the nearest blast radius reads first; other ops keep query order.
func formatHits(r *rows, op graph.Op, hits []graph.Hit) {
	if op == graph.OpImpact {
		hits = slices.Clone(hits)
		slices.SortStableFunc(hits, func(a, b graph.Hit) int { return a.Depth - b.Depth })
	}
	for _, h := range hits {
		line := fmt.Sprintf("d%d %s %s %s", h.Depth, h.Via, h.Tier, h.Node.ID)
		if h.Site != "" {
			line += " at " + h.Site
		}
		if h.From != "" {
			line += " from " + string(h.From)
		}
		r.add("%s", line)
	}
}

func formatPkgEdges(r *rows, edges []graph.PkgEdge) {
	for _, e := range edges {
		r.add("%s -> %s  (%d files, %d sites)", e.From, e.To, e.Files, e.Sites)
	}
}

func formatCycles(r *rows, res graph.Result) {
	if res.Op == graph.OpCycles && len(res.Cycles) == 0 {
		r.add("no cycles")
		return
	}
	for _, c := range res.Cycles {
		ids := make([]string, len(c))
		for i, id := range c {
			ids[i] = string(id)
		}
		r.add("cycle: %s", strings.Join(ids, " -> "))
	}
}

func formatCheck(r *rows, c *graph.CheckReport) {
	if c == nil {
		return
	}
	r.add("violations: %d, waived: %d, complete: %t, clean: %t", len(c.Violations), c.Waived, c.Complete, c.Clean)
	kinds := make([]string, 0, len(c.ByKind))
	for k := range c.ByKind {
		kinds = append(kinds, string(k))
	}
	slices.Sort(kinds)
	for _, k := range kinds {
		r.add("  %s: %d", k, c.ByKind[graph.ViolationKind(k)])
	}
	for _, v := range c.Violations {
		r.add("%s %s (%s) -> %s (%s)  %d sites%s", v.Kind, v.From, v.FromLayer, v.To, v.ToLayer, v.Sites, waived(v))
	}
	for _, q := range c.Quality {
		r.add("%s %s:%d %s: %s", q.Severity, q.File, q.Line, q.Rule, q.Message)
	}
}

func waived(v graph.Violation) string {
	if !v.Waived {
		return ""
	}
	return "  waived: " + v.Reason
}

func formatView(r *rows, v *graph.View) {
	if v == nil {
		return
	}
	r.add("view by %s: %d groups, %d edges", v.Level, len(v.Groups), len(v.Edges))
	for _, g := range v.Groups {
		r.add("group %s  rank %d  %d packages, %d files, %d lines", g.Name, g.Rank, g.Packages, g.Files, g.Lines)
	}
	for _, e := range v.Edges {
		mark := ""
		if e.Violation != "" {
			mark = "  VIOLATION " + string(e.Violation)
		}
		r.add("%s -> %s  (%d packages, %d sites)%s", e.From, e.To, e.Packages, e.Sites, mark)
	}
}

func formatSplit(r *rows, s *graph.Split) {
	if s == nil {
		return
	}
	r.add("split %s by %s: %d parts in %d waves, %d intra-wave edges", s.ID, s.By, len(s.Parts), s.Waves, s.IntraWaveEdges)
	for _, p := range s.Parts {
		line := fmt.Sprintf("%s wave %d  %d files, %d lines  owns %s", p.ID, p.Wave, p.Files, p.Lines,
			strings.Join(p.Owns, ","))
		if len(p.DependsOn) > 0 {
			line += "  depends on " + joinIDs(p.DependsOn)
		}
		r.add("%s", line)
	}
	for _, n := range s.Notes {
		r.add("split note: %s", n)
	}
}

func formatChunks(r *rows, chunks []graph.Chunk) {
	for _, c := range chunks {
		paths := make([]string, 0, len(c.Spans))
		for _, sp := range c.Spans {
			paths = append(paths, fmt.Sprintf("%s:%d-%d", sp.Path, sp.StartLine, sp.EndLine))
		}
		over := ""
		if c.Oversize {
			over = "  oversize"
		}
		r.add("%s #%d  %d lines%s  %s", c.ID, c.Order, c.Lines, over, strings.Join(paths, " "))
	}
}

func formatSlices(r *rows, items []graph.CodeSlice) {
	for _, sl := range items {
		label := string(sl.Symbol)
		if label == "" {
			label = sl.Name
		}
		if sl.SymKind != "" {
			label = string(sl.SymKind) + " " + label
		}
		r.add("=== %s:%d-%d  %s ===", sl.Path, sl.SliceSpan.StartLine, sl.SliceSpan.EndLine, label)
		if sl.Parent != "" {
			r.add("parent: %s", sl.Parent)
		}
		if sl.Truncated {
			r.add("[truncated: showing L%d-%d of decl L%d-%d]",
				sl.SliceSpan.StartLine, sl.SliceSpan.EndLine, sl.DeclSpan.StartLine, sl.DeclSpan.EndLine)
		}
		for line := range strings.SplitSeq(sl.Body, "\n") {
			r.add("%s", line)
		}
		formatSliceCallers(r, sl.Callers)
	}
}

func formatSliceCallers(r *rows, callers []graph.SliceCaller) {
	if len(callers) == 0 {
		return
	}
	r.add("callers (%d):", len(callers))
	for _, c := range callers {
		line := fmt.Sprintf("  %s (%s:%d-%d) at L%d [%s]",
			c.Symbol, c.DeclSpan.Path, c.DeclSpan.StartLine, c.DeclSpan.EndLine, c.Line, c.Tier)
		if c.Snippet != "" {
			line += ": " + c.Snippet
		}
		r.add("%s", line)
	}
}

func joinIDs[T ~string](ids []T) string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = string(id)
	}
	return strings.Join(out, ",")
}
