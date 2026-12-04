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

// RenderSpanTree writes a box-drawing span tree with status badges, durations, and proportion bars.
func RenderSpanTree(w io.Writer, t Theme, roots []*SpanNode) {
	maxMS := maxSpanDuration(roots)
	for _, root := range roots {
		writeSpanLine(w, t, "", root, maxMS, true)
		renderSpanChildren(w, t, "", root.Children, maxMS)
	}
}

func renderSpanChildren(w io.Writer, t Theme, prefix string, children []*SpanNode, maxMS float64) {
	for i, child := range children {
		last := i == len(children)-1
		branch, nextPrefix := "├─ ", prefix+"│  "
		if last {
			branch, nextPrefix = "└─ ", prefix+"   "
		}
		writeSpanLine(w, t, prefix+branch, child, maxMS, false)
		if len(child.Children) > 0 {
			renderSpanChildren(w, t, nextPrefix, child.Children, maxMS)
		}
	}
}

func writeSpanLine(w io.Writer, t Theme, prefix string, n *SpanNode, maxMS float64, isRoot bool) {
	badge := styleStatusBadge(t, n.Status)
	label := n.Label
	if isRoot {
		label = t.Bold(label)
	}
	dur := FormatDurationMS(n.DurationMS)
	bar := miniDurationBar(n.DurationMS, maxMS, 8)
	var b strings.Builder
	b.WriteString(t.Dim(prefix))
	b.WriteString(badge)
	b.WriteByte(' ')
	b.WriteString(label)
	if n.Kind != "" {
		b.WriteByte(' ')
		b.WriteString(t.Cyan(n.Kind))
	}
	b.WriteString("  ")
	b.WriteString(t.Dim(fmt.Sprintf("%7s", dur)))
	if bar != "" {
		b.WriteByte(' ')
		b.WriteString(t.Dim(bar))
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
	case "warn", "fix_required", "not_run", "unjudged", "blocked":
		return t.Warn("[!?]")
	case "skip", "skipped", "canceled":
		return t.Dim("[--]")
	case "running":
		return t.Cyan("[..]")
	default:
		return t.Dim("[  ]")
	}
}

func maxSpanDuration(roots []*SpanNode) float64 {
	var best float64
	var walk func([]*SpanNode)
	walk = func(list []*SpanNode) {
		for _, n := range list {
			if n.DurationMS > best {
				best = n.DurationMS
			}
			walk(n.Children)
		}
	}
	walk(roots)
	return best
}

func miniDurationBar(ms, maxMS float64, width int) string {
	if maxMS <= 0 || width <= 0 {
		return ""
	}
	ratio := math.Max(0, math.Min(1, ms/maxMS))
	filled := int(math.Round(ratio * float64(width)))
	if ms > 0 && filled == 0 {
		filled = 1
	}
	return strings.Repeat("█", filled) + strings.Repeat("░", width-filled)
}

// ProgressBar renders a fixed-width ASCII/Unicode bar with percentage, e.g. "[████████░░░░] 67%".
func ProgressBar(pct float64, width int) string {
	if width <= 0 {
		width = 20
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
