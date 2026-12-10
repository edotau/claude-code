package cli

import (
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/verb"
)

func formatSyncText(w io.Writer, res SyncResult) {
	fmt.Fprintf(w, "parsed: %d  deleted: %d  retyped: %d  pruned_dbs: %d\n",
		res.ParsedFiles, res.DeletedFiles, res.RetypedPackages, res.PrunedDBs)
	formatStatsText(w, graph.Result{Snapshot: res.Snapshot}, false)
	formatNotes(w, res.Notes)
}

func formatStatsText(w io.Writer, r graph.Result, showLangs bool) {
	s := r.Snapshot
	if s.Root != "" {
		fmt.Fprintf(w, "root: %s\n", s.Root)
	}
	if s.Module != "" {
		fmt.Fprintf(w, "module: %s\n", s.Module)
	}
	if s.Head != "" {
		fmt.Fprintf(w, "head: %s  dirty: %t\n", s.Head, s.Dirty)
	}
	fmt.Fprintf(w, "files: %d  packages: %d  symbols: %d  edges: %d\n",
		s.Files, s.Packages, s.Symbols, s.Edges)
	fmt.Fprintf(w, "typed_packages: %d  fallback_files: %d  stale_packages: %d  dropped_calls: %d\n",
		s.TypedPackages, s.FallbackFiles, s.StalePackages, s.DroppedCalls)
	if s.Truncated {
		fmt.Fprintln(w, "truncated: true")
	}
	if showLangs && len(s.Langs) > 0 {
		langs := make([]string, 0, len(s.Langs))
		for l := range s.Langs {
			langs = append(langs, string(l))
		}
		sort.Strings(langs)
		fmt.Fprintln(w, "languages:")
		for _, l := range langs {
			fmt.Fprintf(w, "  %-12s %d\n", l, s.Langs[graph.Lang(l)])
		}
	}
	formatLayerLines(w, r.View)
}

// formatLayerLines prints Go lines per layer, non-test beside test, in layers.toml order.
func formatLayerLines(w io.Writer, v *graph.View) {
	if v == nil || len(v.Groups) == 0 {
		return
	}
	fmt.Fprintln(w, "lines per layer (current tree):")
	var code, tests int
	for _, g := range v.Groups {
		fmt.Fprintf(w, "  %-12s %7d code  %7d test\n", g.Name, g.Lines-g.TestLines, g.TestLines)
		code, tests = code+g.Lines-g.TestLines, tests+g.TestLines
	}
	fmt.Fprintf(w, "  %-12s %7d code  %7d test\n", "total", code, tests)
}

var resultTextFormatters = map[graph.Op]func(io.Writer, graph.Result){
	graph.OpStats:        func(w io.Writer, r graph.Result) { formatStatsText(w, r, len(r.Snapshot.Langs) > 0) },
	graph.OpSymbol:       func(w io.Writer, r graph.Result) { formatNodesText(w, r.Nodes) },
	graph.OpCallers:      formatNeighbourText,
	graph.OpCallees:      formatNeighbourText,
	graph.OpImplementers: formatNeighbourText,
	graph.OpDependents:   formatNeighbourText,
	graph.OpDependencies: formatNeighbourText,
	graph.OpImpact:       formatNeighbourText,
	graph.OpCycles:       func(w io.Writer, r graph.Result) { formatCyclesText(w, r.Cycles) },
	graph.OpCheck:        formatCheckResultText,
	graph.OpView:         formatViewResultText,
	graph.OpSplit:        formatSplitText,
	graph.OpOverlaps:     func(w io.Writer, r graph.Result) { formatOverlapsText(w, r.Overlaps) },
	graph.OpChunks:       func(w io.Writer, r graph.Result) { formatChunksText(w, r.Chunks) },
	graph.OpSlice:        func(w io.Writer, r graph.Result) { formatSlicesText(w, r.Slices) },
}

func formatResultText(w io.Writer, res graph.Result) {
	if fn, ok := resultTextFormatters[res.Op]; ok {
		fn(w, res)
	}
	formatSurfacesText(w, res.Surfaces)
	formatUnresolvedAndMore(w, res.Unresolved, res.More, res.Notes)
}

func formatCheckResultText(w io.Writer, res graph.Result) {
	if res.Check != nil {
		verb.WriteLine(w, formatCheckReport(*res.Check, false))
	}
}

func formatViewResultText(w io.Writer, res graph.Result) {
	if res.View != nil {
		verb.WriteLine(w, formatViewFallback(*res.View, "text"))
	}
}

func formatNodesText(w io.Writer, nodes []graph.Node) {
	if len(nodes) == 0 {
		fmt.Fprintln(w, "none")
		return
	}
	for _, n := range nodes {
		loc := n.File
		if loc == "" {
			loc = n.Path
		}
		if n.Line > 0 {
			loc = fmt.Sprintf("%s:%d-%d", loc, n.Line, max(n.EndLine, n.Line))
		}
		kind := string(n.SymKind)
		if kind == "" {
			kind = string(n.Kind)
		}
		fmt.Fprintf(w, "%-10s %s  %s\n", kind, n.ID, loc)
		if n.Sig != "" {
			fmt.Fprintf(w, "  %s\n", textx.Truncate(n.Sig, 78))
		}
	}
}

func formatNeighbourText(w io.Writer, res graph.Result) {
	if len(res.Hits) > 0 {
		for _, h := range res.Hits {
			line := fmt.Sprintf("d=%d  %s  via %s  tier %s",
				h.Depth, h.Node.ID, h.Via, h.Tier)
			if h.Site != "" {
				line += "  " + h.Site
			}
			fmt.Fprintln(w, line)
		}
		return
	}
	if len(res.PkgEdges) > 0 {
		formatPkgEdgesText(w, res)
		return
	}
	if len(res.Nodes) > 0 {
		formatNodesText(w, res.Nodes)
		return
	}
	fmt.Fprintln(w, "none")
}

// formatSurfacesText lists the declared surfaces a change reaches: what to check, the command, and why.
func formatSurfacesText(w io.Writer, surfaces []graph.Surface) {
	for _, s := range surfaces {
		fmt.Fprintf(w, "also verify %s: %s  (%s)\n", s.Name, strings.Join(s.Verify, ", "), s.Why)
		for _, cmd := range s.Run {
			fmt.Fprintf(w, "  run: %s\n", cmd)
		}
	}
}

func formatCyclesText(w io.Writer, cycles [][]graph.NodeID) {
	if len(cycles) == 0 {
		fmt.Fprintln(w, "none")
		return
	}
	for _, c := range cycles {
		parts := make([]string, len(c))
		for i, id := range c {
			parts[i] = string(id)
		}
		fmt.Fprintln(w, strings.Join(parts, " -> "))
	}
}

func renderCheckOutput(w io.Writer, gb GraphBackend, res graph.Result, showWaived bool) {
	if res.Check == nil {
		fmt.Fprintln(w, "check: incomplete")
		return
	}
	rendered := gb.RenderCheck(*res.Check, showWaived)
	if rendered == "" {
		rendered = formatCheckReport(*res.Check, showWaived)
	}
	verb.WriteLine(w, rendered)
}

func formatCheckReport(r graph.CheckReport, showWaived bool) string {
	var b strings.Builder
	unwaived := countUnwaived(r.Violations)
	if !r.Complete {
		fmt.Fprintf(&b, "incomplete scan (%d violations, %d waived)\n", unwaived, r.Waived)
	} else {
		fmt.Fprintf(&b, "%d violations (%d waived)\n", unwaived, r.Waived)
	}
	for _, v := range r.Violations {
		if !v.Waived || showWaived {
			writeViolationLine(&b, v)
		}
	}
	for _, q := range r.Quality {
		fmt.Fprintf(&b, "  %-14s %s:%d  %s\n", q.Rule, q.File, q.Line, q.Message)
	}
	return b.String()
}

func countUnwaived(violations []graph.Violation) int {
	n := 0
	for _, v := range violations {
		if !v.Waived {
			n++
		}
	}
	return n
}

func writeViolationLine(b *strings.Builder, v graph.Violation) {
	tag := string(v.Kind)
	if v.Waived {
		tag += " (waived)"
	}
	fmt.Fprintf(b, "  %-14s %s -> %s", tag, v.From, v.To)
	if v.File != "" && v.Line > 0 {
		fmt.Fprintf(b, "  %s:%d", v.File, v.Line)
	}
	if v.Reason != "" {
		fmt.Fprintf(b, "  (%s)", v.Reason)
	}
	b.WriteByte('\n')
}

func formatPkgEdgesRaw(w io.Writer, res graph.Result) {
	var lines []string
	for _, e := range res.PkgEdges {
		if e.From.Prefix() == "ext" || e.To.Prefix() == "ext" {
			continue
		}
		lines = append(lines, fmt.Sprintf("%s %s", e.From.Value(), e.To.Value()))
	}
	sort.Strings(lines)
	for _, line := range lines {
		fmt.Fprintln(w, line)
	}
}

func formatPkgEdgesText(w io.Writer, res graph.Result) {
	if len(res.PkgEdges) == 0 {
		fmt.Fprintln(w, "none")
		return
	}
	for _, e := range res.PkgEdges {
		fmt.Fprintf(w, "%s -> %s  files: %d  sites: %d\n",
			e.From.Value(), e.To.Value(), e.Files, e.Sites)
	}
}

func renderViewOutput(streams verb.IO, gb GraphBackend, res graph.Result, format string) int {
	if res.View == nil {
		return verb.ExitOK
	}
	rendered, err := gb.RenderView(*res.View, format)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code graph view: %v\n", err)
		return verb.ExitRuntime
	}
	if rendered == "" {
		rendered = formatViewFallback(*res.View, format)
	}
	verb.WriteLine(streams.Out, rendered)
	return verb.ExitOK
}

func formatViewFallback(v graph.View, format string) string {
	var b strings.Builder
	switch format {
	case "mermaid":
		b.WriteString("flowchart TB\n")
		for _, e := range v.Edges {
			arrow := "-->"
			if e.Violation != "" {
				arrow = "-.->"
			}
			fmt.Fprintf(&b, "  %q %s|%d| %q\n", e.From, arrow, e.Sites, e.To)
		}
	case "dot":
		b.WriteString("digraph codegraph {\n")
		for _, e := range v.Edges {
			fmt.Fprintf(&b, "  %q -> %q [label=\"%d\"];\n", e.From, e.To, e.Sites)
		}
		b.WriteString("}\n")
	default:
		fmt.Fprintf(&b, "level: %s  groups: %d  edges: %d\n", v.Level, len(v.Groups), len(v.Edges))
		for _, g := range v.Groups {
			fmt.Fprintf(&b, "  [%d] %-16s pkgs: %d  files: %d  lines: %d\n",
				g.Rank, g.Name, g.Packages, g.Files, g.Lines)
		}
		for _, e := range v.Edges {
			viol := ""
			if e.Violation != "" {
				viol = " [" + string(e.Violation) + "]"
			}
			fmt.Fprintf(&b, "  %s -> %s  pkgs: %d  sites: %d%s\n",
				e.From, e.To, e.Packages, e.Sites, viol)
		}
	}
	return b.String()
}

func formatSplitText(w io.Writer, res graph.Result) {
	if res.Split == nil {
		fmt.Fprintln(w, "none")
		return
	}
	s := res.Split
	fmt.Fprintf(w, "split: %s  by: %s  waves: %d  parts: %d  intra_wave_edges: %d\n",
		s.ID, s.By, s.Waves, len(s.Parts), s.IntraWaveEdges)
	fmt.Fprintf(w, "counts: files=%d  directories=%d  packages=%d\n",
		s.Counts.Files, s.Counts.Directories, s.Counts.Packages)
	for _, p := range s.Parts {
		fmt.Fprintf(w, "  %s (wave %d) root=%s  pkgs=%d  files=%d  lines=%d\n",
			p.ID, p.Wave, p.Root, len(p.Packages), p.Files, p.Lines)
		if len(p.DependsOn) > 0 {
			fmt.Fprintf(w, "    depends_on: %v\n", p.DependsOn)
		}
		if len(p.Owns) > 0 {
			fmt.Fprintf(w, "    owns: %s\n", strings.Join(p.Owns, ", "))
		}
	}
	formatNotes(w, s.Notes)
}

func formatSplitMermaid(s graph.Split) string {
	var b strings.Builder
	b.WriteString("flowchart LR\n")
	for _, p := range s.Parts {
		fmt.Fprintf(&b, "  %s[\"%s %s (%d files)\"]\n", p.ID, p.ID, p.Root, p.Files)
		for _, dep := range p.DependsOn {
			fmt.Fprintf(&b, "  %s --> %s\n", p.ID, dep)
		}
	}
	return b.String()
}

func formatOverlapsText(w io.Writer, overlaps []graph.Overlap) {
	if len(overlaps) == 0 {
		fmt.Fprintln(w, "none")
		return
	}
	for _, o := range overlaps {
		ev := ""
		if len(o.Evidence) > 0 {
			ev = "  (" + strings.Join(o.Evidence, ", ") + ")"
		}
		fmt.Fprintf(w, "%s -> %s  reason: %s  tier: %s%s\n",
			o.FromTask, o.ToTask, o.Reason, o.Tier, ev)
	}
}

func formatChunksText(w io.Writer, chunks []graph.Chunk) {
	if len(chunks) == 0 {
		fmt.Fprintln(w, "none")
		return
	}
	for _, c := range chunks {
		over := ""
		if c.Oversize {
			over = " [oversize]"
		}
		fmt.Fprintf(w, "%s  part: %s  order: %d  lines: %d  spans: %d%s\n",
			c.ID, c.Part, c.Order, c.Lines, len(c.Spans), over)
		for _, sp := range c.Spans {
			fmt.Fprintf(w, "  %s:%d-%d\n", sp.Path, sp.StartLine, sp.EndLine)
		}
	}
}

func formatSlicesText(w io.Writer, items []graph.CodeSlice) {
	if len(items) == 0 {
		fmt.Fprintln(w, "none")
		return
	}
	for i, sl := range items {
		if i > 0 {
			fmt.Fprintln(w)
		}
		label := string(sl.Symbol)
		if label == "" {
			label = sl.Name
		}
		if sl.SymKind != "" {
			label = string(sl.SymKind) + " " + label
		}
		fmt.Fprintf(w, "=== %s:%d-%d  %s ===\n", sl.Path, sl.SliceSpan.StartLine, sl.SliceSpan.EndLine, label)
		if sl.Parent != "" {
			fmt.Fprintf(w, "parent: %s\n", sl.Parent)
		}
		if sl.Truncated {
			fmt.Fprintf(w, "[truncated: showing L%d-%d of decl L%d-%d]\n",
				sl.SliceSpan.StartLine, sl.SliceSpan.EndLine, sl.DeclSpan.StartLine, sl.DeclSpan.EndLine)
		}
		verb.WriteLine(w, sl.Body)
		formatSliceCallersText(w, sl.Callers)
	}
}

func formatSliceCallersText(w io.Writer, callers []graph.SliceCaller) {
	if len(callers) == 0 {
		return
	}
	fmt.Fprintf(w, "callers (%d):\n", len(callers))
	for _, c := range callers {
		fmt.Fprintf(w, "  %s (%s:%d-%d) at L%d [%s]",
			c.Symbol, c.DeclSpan.Path, c.DeclSpan.StartLine, c.DeclSpan.EndLine, c.Line, c.Tier)
		if c.Snippet != "" {
			fmt.Fprintf(w, ": %s", textx.Truncate(c.Snippet, 96))
		}
		fmt.Fprintln(w)
	}
}

func formatReadmeCheckText(w io.Writer, res ReadmeResult) {
	if res.Equal {
		fmt.Fprintln(w, "readme: up to date")
		return
	}
	printReadmeGroup(w, "added", res.Added)
	printReadmeGroup(w, "removed", res.Removed)
	printReadmeGroup(w, "changed", res.ChangedItems)
}

func printReadmeGroup(w io.Writer, label string, items []string) {
	fmt.Fprintf(w, "%s:\n", label)
	if len(items) == 0 {
		fmt.Fprintln(w, "  (none)")
		return
	}
	sorted := slices.Clone(items)
	sort.Strings(sorted)
	for _, item := range sorted {
		fmt.Fprintf(w, "  %s\n", item)
	}
}

func formatUnresolvedAndMore(w io.Writer, unresolved []string, more int, notes []string) {
	for _, u := range unresolved {
		fmt.Fprintf(w, "unresolved: %s\n", u)
	}
	if more > 0 {
		fmt.Fprintf(w, "more: %d truncated\n", more)
	}
	formatNotes(w, notes)
}

func formatNotes(w io.Writer, notes []string) {
	for _, n := range notes {
		fmt.Fprintf(w, "note: %s\n", n)
	}
}
