package tree

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/ansi"
)

// FormatText takes the clock explicitly so running durations do not make snapshots nondeterministic.
func FormatText(tree Tree, now time.Time) string {
	var out strings.Builder
	out.WriteString("STATUS DISPATCH AGENT MODEL PROVIDER PROFILE TOKENS_IN TOKENS_OUT DURATION\n")
	for _, group := range tree.Groups {
		label := string(group.Run)
		if label == "" {
			label = "standalone"
		}
		out.WriteString("run ")
		out.WriteString(field(label))
		out.WriteString("\n")
		writeNodes(&out, group.Roots, now)
	}
	return out.String()
}

func writeNodes(out *strings.Builder, roots []*Node, now time.Time) {
	stack := reverseNodes(nil, roots)
	for len(stack) > 0 {
		node := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		d := node.Dispatch
		row := fmt.Sprintf("%s%s %s %s %s %s %s %d %d %s\n", strings.Repeat("  ", node.Depth),
			glyph(d.Status), field(string(d.ID)), field(string(d.Route.Agent)), field(string(d.Route.Model)),
			field(string(d.Route.Provider)), field(string(d.Route.Profile)), d.Usage.InputTokens,
			d.Usage.OutputTokens, duration(d, now))
		out.WriteString(row)
		stack = reverseNodes(stack, node.Children)
	}
}

func reverseNodes(stack, nodes []*Node) []*Node {
	for _, node := range slices.Backward(nodes) {
		stack = append(stack, node)
	}
	return stack
}

func glyph(s status.DispatchStatus) string {
	switch s {
	case status.DispatchOK:
		return "✔"
	case status.DispatchFailed, status.DispatchLost:
		return "✘"
	case status.DispatchRunning:
		return "●"
	case status.DispatchCanceled:
		return "−"
	default:
		return "?"
	}
}

func duration(d *subagents.Dispatch, now time.Time) string {
	if d.Status == status.DispatchRunning && !d.Time.IsZero() {
		return max(time.Duration(0), now.Sub(d.Time)).Round(time.Millisecond).String()
	}
	return (time.Duration(d.DurationMS) * time.Millisecond).String()
}

// Persisted labels cannot inject extra rows or terminal control sequences into a plain-text view.
func field(value string) string {
	if value == "" {
		return "-"
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return '_'
		}
		return r
	}, value)
}

// View is how a tree is drawn: the colours, the columns available, and whether a row carries its id, role and runner.
type View struct {
	Theme  ansi.Theme
	Width  int // columns available; 0 means unbounded, as when piped
	Detail bool
	Now    time.Time
}

// Line is one drawn row; ID is empty for a heading, so an interactive view knows which rows can be selected.
type Line struct {
	Text  string
	ID    ids.DispatchID
	Depth int
}

// Render is Lines joined, one row a line.
func Render(t Tree, v View) string {
	var b strings.Builder
	for _, line := range Lines(t, v) {
		b.WriteString(line.Text)
		b.WriteByte('\n')
	}
	return b.String()
}

// Lines draws the tree for a view.
func Lines(t Tree, v View) []Line {
	var lines []Line
	for row := range strings.SplitSeq(strings.TrimRight(FormatText(t, v.Now), "\n"), "\n") {
		lines = append(lines, Line{Text: row})
	}
	return lines
}
