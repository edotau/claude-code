package layers

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
)

// textWidth is the column budget of every text rendering.
const textWidth = 80

// topTargets caps the "top targets" list of the check report.
const topTargets = 10

// builtMark is the marker for groups and layers that hold code.
const builtMark = "✔"

// violationStyle is the Mermaid linkStyle for a violating edge: red and dashed.
const violationStyle = "stroke:#d00,stroke-width:2px,stroke-dasharray:5 5"

// RenderText prints a view's groups and edges within 80 columns.
func RenderText(v graph.View) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "view: %s  (%d groups, %d edges)\n", v.Level, len(v.Groups), len(v.Edges))
	fmt.Fprintf(&sb, "%-5s %-40s %5s %6s %8s %s\n", "rank", "group", "pkgs", "files", "lines", "built")
	for _, g := range v.Groups {
		built := ""
		if g.Built {
			built = builtMark
		}
		fmt.Fprintf(&sb, "%-5s %-40s %5d %6d %8d %s\n", rankText(g.Rank), clip(g.Name, 40), g.Packages, g.Files,
			g.Lines, built)
	}
	if len(v.Edges) == 0 {
		return sb.String()
	}
	sb.WriteString("\nedges (from -> to: sites, package pairs)\n")
	for _, e := range v.Edges {
		line := fmt.Sprintf("%s -> %s: %d sites, %d pkgs", e.From, e.To, e.Sites, e.Packages)
		if e.Violation != "" {
			line += "  !" + string(e.Violation)
		}
		sb.WriteString(clip(line, textWidth))
		sb.WriteString("\n")
	}
	return sb.String()
}

func rankText(rank int) string {
	if rank == unassignedRank {
		return "-"
	}
	return strconv.Itoa(rank)
}

// clip keeps rendered rows inside the column budget, marking the cut with an ellipsis.
func clip(s string, width int) string {
	runes := []rune(s)
	if len(runes) <= width {
		return s
	}
	return string(runes[:width-1]) + "…"
}

// RenderMermaid draws built groups as a top-down flowchart; violating edges are red dashed arrows.
func RenderMermaid(v graph.View) string {
	var sb strings.Builder
	sb.WriteString("flowchart TB\n")
	ids := map[string]string{}
	for _, g := range v.Groups {
		if !g.Built {
			continue
		}
		ids[g.Name] = fmt.Sprintf("g%d", len(ids))
		fmt.Fprintf(&sb, "  %s[\"%s %s %s\"]\n", ids[g.Name], rankText(g.Rank), mermaidText(g.Name), builtMark)
	}
	writeMermaidEdges(&sb, ids, v.Edges)
	return sb.String()
}

// writeMermaidEdges draws the edges between drawn nodes and colours the violating ones red.
func writeMermaidEdges(sb *strings.Builder, ids map[string]string, edges []graph.GroupEdge) {
	var red []int
	link := 0
	for _, e := range edges {
		from, fromOK := ids[e.From]
		to, toOK := ids[e.To]
		if !fromOK || !toOK {
			continue
		}
		sb.WriteString(mermaidEdge(from, to, e))
		sb.WriteString("\n")
		if e.Violation != "" {
			red = append(red, link)
		}
		link++
	}
	sb.WriteString(linkStyles(red))
}

func mermaidEdge(from, to string, e graph.GroupEdge) string {
	if e.Violation != "" {
		return fmt.Sprintf("  %s -.->|%s %d| %s", from, e.Violation, e.Sites, to)
	}
	return fmt.Sprintf("  %s -->|%d| %s", from, e.Sites, to)
}

func linkStyles(indexes []int) string {
	if len(indexes) == 0 {
		return ""
	}
	parts := make([]string, len(indexes))
	for i, n := range indexes {
		parts[i] = strconv.Itoa(n)
	}
	return fmt.Sprintf("  linkStyle %s %s\n", strings.Join(parts, ","), violationStyle)
}

// mermaidText escapes the characters that end a quoted Mermaid label.
func mermaidText(s string) string {
	return strings.NewReplacer(`"`, "#quot;", "<", "#lt;", ">", "#gt;").Replace(s)
}

// RenderDOT renders a view as a Graphviz digraph; violating edges are red and dashed.
func RenderDOT(v graph.View) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "digraph %s {\n  rankdir=TB;\n  node [shape=box];\n", dotQuote("view_"+string(v.Level)))
	for _, g := range v.Groups {
		label := `"` + dotEscape(rankText(g.Rank)+" "+g.Name) + `\n` +
			dotEscape(fmt.Sprintf("%d pkgs, %d files", g.Packages, g.Files)) + `"`
		style := ""
		if !g.Built {
			style = ", style=dashed"
		}
		fmt.Fprintf(&sb, "  %s [label=%s%s];\n", dotQuote(g.Name), label, style)
	}
	for _, e := range v.Edges {
		attrs := "label=" + dotQuote(strconv.Itoa(e.Sites))
		if e.Violation != "" {
			attrs = fmt.Sprintf("label=%s, color=red, fontcolor=red, style=dashed",
				dotQuote(fmt.Sprintf("%s %d", e.Violation, e.Sites)))
		}
		fmt.Fprintf(&sb, "  %s -> %s [%s];\n", dotQuote(e.From), dotQuote(e.To), attrs)
	}
	sb.WriteString("}\n")
	return sb.String()
}

func dotQuote(s string) string {
	return `"` + dotEscape(s) + `"`
}

func dotEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}

// RenderCheckText prints the banner, counts by kind, top targets, one row per violation and a quality summary.
func RenderCheckText(r graph.CheckReport, showWaived bool) string {
	var sb strings.Builder
	sb.WriteString(checkBanner(r))
	sb.WriteString("\n")
	writeByKind(&sb, r.ByKind)
	writeTargets(&sb, r.ByTarget)
	writeRows(&sb, "violations", r.Violations, false)
	if showWaived {
		writeRows(&sb, "waived", r.Violations, true)
	}
	writeQuality(&sb, r.Quality)
	return sb.String()
}

func checkBanner(r graph.CheckReport) string {
	unwaived := len(r.Violations) - r.Waived
	switch {
	case !r.Complete:
		return fmt.Sprintf("INCOMPLETE: not every file was listed and parsed; %d violations so far (%d waived)",
			unwaived, r.Waived)
	case r.Clean:
		return fmt.Sprintf("clean: 0 violations (%d waived)", r.Waived)
	}
	return fmt.Sprintf("%d violations (%d waived)", unwaived, r.Waived)
}

func writeByKind(sb *strings.Builder, byKind map[graph.ViolationKind]int) {
	if len(byKind) == 0 {
		return
	}
	kinds := make([]string, 0, len(byKind))
	for k := range byKind {
		kinds = append(kinds, string(k))
	}
	sort.Strings(kinds)
	sb.WriteString("\nby kind\n")
	for _, k := range kinds {
		fmt.Fprintf(sb, "  %-14s %d\n", k, byKind[graph.ViolationKind(k)])
	}
}

func writeTargets(sb *strings.Builder, targets []graph.TargetCount) {
	if len(targets) == 0 {
		return
	}
	sb.WriteString("\ntop targets (sites)\n")
	for i, t := range targets {
		if i == topTargets {
			fmt.Fprintf(sb, "  ... %d more\n", len(targets)-topTargets)
			break
		}
		sb.WriteString(clip(fmt.Sprintf("  %5d  %s", t.Sites, t.To), textWidth))
		sb.WriteString("\n")
	}
}

func writeRows(sb *strings.Builder, title string, viols []graph.Violation, waived bool) {
	var rows []graph.Violation
	for _, v := range viols {
		if v.Waived == waived {
			rows = append(rows, v)
		}
	}
	if len(rows) == 0 {
		return
	}
	fmt.Fprintf(sb, "\n%s\n", title)
	for _, v := range rows {
		sb.WriteString(clip(fmt.Sprintf("  %-12s %s", v.Kind, violationPair(v)), textWidth))
		sb.WriteString("\n")
		if detail := violationDetail(v); detail != "" {
			sb.WriteString(clip("      "+detail, textWidth))
			sb.WriteString("\n")
		}
	}
}

func violationPair(v graph.Violation) string {
	from := v.From.Value()
	if v.FromLayer != "" {
		from += " (" + string(v.FromLayer) + ")"
	}
	if v.To == "" {
		return from
	}
	to := v.To.Value()
	if v.ToLayer != "" && v.ToLayer != v.FromLayer {
		to += " (" + string(v.ToLayer) + ")"
	}
	return from + " -> " + to
}

func violationDetail(v graph.Violation) string {
	var parts []string
	if v.File != "" {
		parts = append(parts, fmt.Sprintf("%s:%d", v.File, v.Line))
	}
	if v.Sites > 1 {
		parts = append(parts, fmt.Sprintf("%d sites", v.Sites))
	}
	if v.Reason != "" {
		parts = append(parts, v.Reason)
	}
	return strings.Join(parts, "  ")
}

func writeQuality(sb *strings.Builder, findings []graph.QualityFinding) {
	if len(findings) == 0 {
		return
	}
	counts := map[string]int{}
	for _, f := range findings {
		counts[string(f.Severity)+" "+f.Rule]++
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fmt.Fprintf(sb, "\nquality (%d findings)\n", len(findings))
	for _, k := range keys {
		sb.WriteString(clip(fmt.Sprintf("  %5d  %s", counts[k], k), textWidth))
		sb.WriteString("\n")
	}
	for _, f := range findings {
		row := fmt.Sprintf("  %s %s  %s:%d  %s", f.Severity, f.Rule, f.File, f.Line, f.Message)
		sb.WriteString(clip(row, textWidth))
		sb.WriteString("\n")
	}
}
