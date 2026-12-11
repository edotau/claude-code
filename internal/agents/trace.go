package agents

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/tree"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/verb"
)

const agentsTraceUsage = "claude-code agents trace [<dispatch-id>] [--dir D] [--limit N] [--format tree|json]"

func runAgentsTrace(_ context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("agents trace", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := fs.String("dir", DispatchDir(), "dispatch record directory")
	limit := fs.Int("limit", 10, "max root trace groups to show (0 = all)")
	format := fs.String("format", "tree", "output format (tree|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(agentsTraceUsage))
	if code != -1 {
		return code
	}
	if len(pos) > 1 || (*format != "tree" && *format != "json") {
		verb.PaintUsage(streams.Err, verb.UsageLine(agentsTraceUsage))
		return verb.ExitUsage
	}
	filterID := ""
	if len(pos) == 1 {
		filterID = strings.TrimSpace(pos[0])
	}
	built := tree.Build(tree.NewReader(*dir).Read())
	roots := buildDispatchTraceSpans(built, filterID, *limit, time.Now())
	if *format == "json" {
		return verb.WriteJSONExit(streams, verb.NonNilSlice(roots))
	}
	if len(roots) == 0 {
		fmt.Fprintln(streams.Out, "no matching dispatches recorded")
		return verb.ExitOK
	}
	ansi.RenderSpanTree(streams.Out, ansi.ThemeNamed(streams.Out, ansi.MinimalGradient), roots)
	return verb.ExitOK
}

func formatAgentsStatusRow(w io.Writer, d *subagents.Dispatch) {
	theme := ansi.ThemeNamed(w, ansi.MinimalGradient)
	role, marker := ansi.RoleMuted, "−"
	switch d.Status {
	case status.DispatchRunning:
		role, marker = ansi.RoleRunning, "●"
	case status.DispatchOK:
		role, marker = ansi.RoleOK, "✔"
	case status.DispatchFailed, status.DispatchLost:
		role, marker = ansi.RoleFail, "✘"
	}
	agent := cmp.Or(strings.TrimSpace(d.AgentType), string(d.Route.Agent))
	prefix := fmt.Sprintf("%-30s %-9s %-9s ", d.ID, d.Status, agent)
	model := textx.Truncate(d.Route.DisplayModel(), max(1, 78-ansi.VisibleLen(prefix)))
	fmt.Fprintf(w, "%s %-30s %s %-9s %s\n", theme.Role(role, marker), d.ID,
		theme.Role(role, fmt.Sprintf("%-9s", d.Status)), agent, theme.Role(ansi.RoleModel, model))
}

func buildDispatchTraceSpans(built tree.Tree, filterID string, limit int, now time.Time) []*ansi.SpanNode {
	var roots []*ansi.SpanNode
	for _, group := range built.Groups {
		for _, r := range group.Roots {
			if filterID != "" && !dispatchTreeHasID(r, filterID) {
				continue
			}
			roots = append(roots, dispatchNodeSpan(r, now))
		}
	}
	if limit > 0 && len(roots) > limit {
		roots = roots[:limit]
	}
	return roots
}

func dispatchTreeHasID(n *tree.Node, id string) bool {
	if n == nil || n.Dispatch == nil {
		return false
	}
	if string(n.Dispatch.ID) == id || string(n.Dispatch.Trace.Run) == id {
		return true
	}
	for _, c := range n.Children {
		if dispatchTreeHasID(c, id) {
			return true
		}
	}
	return false
}

func dispatchNodeSpan(n *tree.Node, now time.Time) *ansi.SpanNode {
	d := n.Dispatch
	durMS := float64(d.DurationMS)
	if d.Status == status.DispatchRunning && !d.Time.IsZero() {
		durMS = float64(max(time.Duration(0), now.Sub(d.Time))) / float64(time.Millisecond)
	}
	kind := cmp.Or(strings.TrimSpace(d.AgentType), string(d.Route.Agent), "agent")
	if d.Route.Model != "" {
		kind += "[" + d.Route.DisplayModel() + "]"
	}
	detail := fmt.Sprintf("in:%d out:%d", d.Usage.InputTokens, d.Usage.OutputTokens)
	if d.Route.Runner != "" {
		detail = string(d.Route.Runner) + "  " + detail
	}
	if lat := formatDispatchLatency(d.FirstTokenMS, d.DurationMS, d.Usage.OutputTokens); lat != "" {
		detail += "  " + lat
	}
	span := &ansi.SpanNode{
		ID: string(d.ID), Label: string(d.ID), Kind: kind,
		Status: string(d.Status), DurationMS: durMS, Detail: detail,
	}
	for _, child := range n.Children {
		span.Children = append(span.Children, dispatchNodeSpan(child, now))
	}
	return span
}

func formatDispatchLatency(firstMS, durMS, outTokens int64) string {
	if firstMS <= 0 {
		return ""
	}
	s := fmt.Sprintf("ttft:%dms", firstMS)
	if decodeMS := durMS - firstMS; outTokens >= 16 && decodeMS >= 100 {
		otps := float64(outTokens) * 1000 / float64(decodeMS)
		s += fmt.Sprintf(" otps:%.0ftok/s", otps)
	}
	return s
}
