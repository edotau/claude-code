package ansi

import (
	"fmt"
	"io"
	"math"
	"strings"
)

// SpanNode is one timed node in a rendered workflow, review, eval, or dispatch span tree.
type SpanNode struct {
	ID         string
	ParentID   string
	Label      string
	Kind       string
	Status     string // ok | fail | warn | skip | running
	DurationMS float64
	Detail     string
	Children   []*SpanNode
}

// BuildSpanTree links flat spans into root trees by ParentID while preserving input order.
func BuildSpanTree(flat []SpanNode) []*SpanNode {
	nodes := make([]*SpanNode, len(flat))
	byID := make(map[string]*SpanNode, len(flat))
	for i := range flat {
		cp := flat[i]
		cp.Children = nil
		nodes[i] = &cp
		if cp.ID != "" {
			byID[cp.ID] = nodes[i]
		}
	}
	var roots []*SpanNode
	for _, n := range nodes {
		if n.ParentID != "" && n.ParentID != n.ID {
			if p, ok := byID[n.ParentID]; ok {
				p.Children = append(p.Children, n)
				continue
			}
		}
		roots = append(roots, n)
	}
	return roots
}

// RenderSpanTree writes a clean box-drawing span tree with status badges, timings, and details.
func RenderSpanTree(w io.Writer, t Theme, roots []*SpanNode) {
	seen := map[*SpanNode]bool{}
	for _, root := range roots {
		if root == nil || seen[root] {
			continue
		}
		seen[root] = true
		writeSpanLine(w, t, "", root, true)
		renderSpanChildren(w, t, "", root.Children, seen)
	}
}

func renderSpanChildren(w io.Writer, t Theme, prefix string, children []*SpanNode, seen map[*SpanNode]bool) {
	for i, child := range children {
		if child == nil || seen[child] {
			continue
		}
		seen[child] = true
		last := i == len(children)-1
		branch, nextPrefix := "├─ ", prefix+"│  "
		if last {
			branch, nextPrefix = "└─ ", prefix+"   "
		}
		writeSpanLine(w, t, prefix+branch, child, false)
		if len(child.Children) > 0 {
			renderSpanChildren(w, t, nextPrefix, child.Children, seen)
		}
	}
}

func writeSpanLine(w io.Writer, t Theme, prefix string, n *SpanNode, isRoot bool) {
	var b strings.Builder
	b.WriteString(t.Dim(prefix))
	b.WriteString(styleStatusBadge(t, n.Status))
	b.WriteByte(' ')
	if isRoot {
		b.WriteString(t.Bold(n.Label))
	} else {
		b.WriteString(n.Label)
	}
	if n.Kind != "" {
		b.WriteByte(' ')
		b.WriteString(t.Cyan(n.Kind))
	}
	if n.DurationMS > 0 {
		b.WriteString("  ")
		b.WriteString(t.Dim(FormatDurationMS(n.DurationMS)))
	}
	if n.Detail != "" {
		b.WriteString("  ")
		b.WriteString(n.Detail)
	}
	b.WriteByte('\n')
	_, _ = io.WriteString(w, b.String())
}

func styleStatusBadge(t Theme, status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "ok", "pass", "passed", "ship":
		return t.OK("[ok]")
	case "fail", "failed", "error", "block", "lost":
		return t.Err("[!!]")
	case "warn", "fix_required", "fix required", "not_run", "unjudged", "blocked":
		return t.Warn("[!?]")
	case "skip", "skipped", "canceled":
		return t.Dim("[--]")
	case "running":
		return t.Cyan("[..]")
	default:
		return t.Dim("[  ]")
	}
}

// ProgressBar renders a fixed-width bar with percentage, e.g. "[████████░░░░] 67%".
func ProgressBar(pct float64, width int) string {
	if width <= 0 {
		width = 20
	}
	if math.IsNaN(pct) || math.IsInf(pct, 0) {
		pct = 0
	}
	clamped := math.Max(0, math.Min(100, pct))
	filled := int(math.Round((clamped / 100) * float64(width)))
	return fmt.Sprintf("[%s%s] %3.0f%%", strings.Repeat("█", filled), strings.Repeat("░", width-filled), clamped)
}

// FormatDurationMS formats milliseconds into compact human-readable durations.
func FormatDurationMS(ms float64) string {
	if ms <= 0 {
		return "0ms"
	}
	if ms < 1000 {
		return fmt.Sprintf("%.0fms", ms)
	}
	sec := ms / 1000
	if sec < 60 {
		return fmt.Sprintf("%.2fs", sec)
	}
	mins := int(sec) / 60
	rem := int(sec) % 60
	return fmt.Sprintf("%dm%02ds", mins, rem)
}
