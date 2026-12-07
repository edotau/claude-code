package tree

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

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

// Lines draws the tree for a view: a heading per repository, a session line under it, then the session's rows.
func Lines(t Tree, v View) []Line {
	dr := drawer{v: v, now: v.Now}
	if dr.now.IsZero() {
		dr.now = time.Now()
	}
	var lines []Line
	for _, repo := range blocks(t) {
		lines = append(lines, dr.heading(cell{{repo.name, ansi.RoleAgent}}))
		for _, s := range repo.sessions {
			lines = append(lines, dr.heading(cell{{"  ", plain}, {s.label, ansi.RoleRule}}))
			lines = append(lines, dr.block(s.roots)...)
		}
	}
	return lines
}

// plain marks a seg that is printed without a role, such as padding.
const plain = ansi.Role(-1)

type seg struct {
	text string
	role ansi.Role
}

// cell is styled text; widths are counted on the unstyled runes, so fitting never sees an escape.
type cell []seg

func (c cell) width() int {
	n := 0
	for _, s := range c {
		n += utf8.RuneCountInString(s.text)
	}
	return n
}

func (c cell) paint(th ansi.Theme) string {
	var b strings.Builder
	for _, s := range c {
		if s.role == plain {
			b.WriteString(s.text)
		} else {
			b.WriteString(th.Role(s.role, s.text))
		}
	}
	return b.String()
}

// clip keeps the first n-1 runes and an ellipsis in the role of the last kept text.
func clip(c cell, n int) cell {
	if c.width() <= n {
		return c
	}
	if n <= 0 {
		return nil
	}
	var out cell
	left, role := n-1, plain
	for _, s := range c {
		if left <= 0 {
			break
		}
		if r := []rune(s.text); len(r) > left {
			s.text = string(r[:left])
		}
		out, role = append(out, s), s.role
		left -= utf8.RuneCountInString(s.text)
	}
	return append(out, seg{"…", role})
}

// Columns of a dispatch row, left to right.
const (
	colLead = iota // guides, marker and agent
	colModel
	colProvider
	colTokens
	colAge
	colElapsed
	colID
	colRole
	colRunner
	numCols
)

const (
	colSep   = "  "
	indent   = "    "
	minModel = 3
)

var rightAligned = [numCols]bool{colTokens: true, colAge: true, colElapsed: true}

// dropOrder is how columns leave a row that is too wide; the detail columns go first, then age, tokens, provider.
var dropOrder = []int{colRunner, colRole, colID, colAge, colTokens, colProvider}

type row struct {
	cells [numCols]cell
	id    ids.DispatchID
	depth int
}

type drawer struct {
	v   View
	now time.Time
}

func (dr drawer) heading(c cell) Line {
	if dr.v.Width > 0 {
		c = clip(c, dr.v.Width)
	}
	return Line{Text: c.paint(dr.v.Theme)}
}

func (dr drawer) block(roots []*Node) []Line {
	var rows []row
	for _, root := range roots {
		rows = dr.addNode(rows, root, "", "")
	}
	widths := columnWidths(rows)
	fit(&widths, dr.v.Width)
	lines := make([]Line, 0, len(rows))
	for _, r := range rows {
		text := joinRow(r, widths, dr.v.Width).paint(dr.v.Theme)
		lines = append(lines, Line{Text: text, ID: r.id, Depth: r.depth})
	}
	return lines
}

// addNode appends n and its subtree; lead is n's own guide and pad is what its children's guides continue under.
func (dr drawer) addNode(rows []row, n *Node, lead, pad string) []row {
	rows = append(rows, dr.row(n, lead))
	for i, child := range n.Children {
		guide, next := "├─ ", "│  "
		if i == len(n.Children)-1 {
			guide, next = "└─ ", "   "
		}
		rows = dr.addNode(rows, child, pad+guide, pad+next)
	}
	return rows
}

func (dr drawer) row(n *Node, lead string) row {
	d := n.Dispatch
	body := func(r ansi.Role) ansi.Role {
		if d.Status == status.DispatchRunning {
			return r
		}
		return ansi.RoleMuted
	}
	text := func(s string, r ansi.Role) cell {
		if s == "" {
			return nil
		}
		return cell{{s, r}}
	}
	out := row{id: d.ID, depth: n.Depth}
	out.cells[colLead] = cell{{indent, plain}, {lead, ansi.RoleRule}, {glyph(d.Status), markerRole(d.Status)},
		{" ", plain}, {field(string(d.Route.Agent)), body(ansi.RoleAgent)}}
	out.cells[colModel] = text(field(string(servedModel(d))), body(ansi.RoleModel))
	out.cells[colProvider] = text(field(string(d.Route.Provider))+"·"+field(string(d.Route.Profile)), body(ansi.RoleProvider))
	out.cells[colTokens] = text(tokensText(d), body(ansi.RoleMuted))
	out.cells[colAge] = text(ageText(d, dr.now), body(ansi.RoleMuted))
	out.cells[colElapsed] = text(elapsedText(d, dr.now), body(ansi.RoleMuted))
	if dr.v.Detail {
		out.cells[colID] = text(field(string(d.ID)), ansi.RoleMuted)
		out.cells[colRole] = text(field(string(d.Role)), ansi.RoleMuted)
		out.cells[colRunner] = text(field(string(d.Route.Runner)), ansi.RoleMuted)
	}
	return out
}

func servedModel(d *subagents.Dispatch) string {
	if d.Route.Served != "" {
		return string(d.Route.Served)
	}
	return string(d.Route.Model)
}

func markerRole(s status.DispatchStatus) ansi.Role {
	switch s {
	case status.DispatchRunning:
		return ansi.RoleRunning
	case status.DispatchOK:
		return ansi.RoleOK
	case status.DispatchFailed, status.DispatchLost:
		return ansi.RoleFail
	default:
		return ansi.RoleMuted
	}
}

// columnWidths is the widest cell of each column in a session block; a column with no text has width 0 and is hidden.
func columnWidths(rows []row) [numCols]int {
	var w [numCols]int
	for _, r := range rows {
		for c, cl := range r.cells {
			w[c] = max(w[c], cl.width())
		}
	}
	return w
}

func totalWidth(w *[numCols]int) int {
	total, shown := 0, 0
	for _, n := range w {
		if n > 0 {
			total += n
			shown++
		}
	}
	return total + max(0, shown-1)*len(colSep)
}

// fit narrows widths to limit: whole columns drop in dropOrder, then the model is clipped, then the lead column.
func fit(w *[numCols]int, limit int) {
	if limit <= 0 {
		return
	}
	for _, c := range dropOrder {
		if totalWidth(w) <= limit {
			return
		}
		w[c] = 0
	}
	if over := totalWidth(w) - limit; over > 0 && w[colModel] > 0 {
		if w[colModel]-over >= minModel {
			w[colModel] -= over
		} else {
			w[colModel] = 0
		}
	}
	if over := totalWidth(w) - limit; over > 0 {
		w[colLead] = max(1, w[colLead]-over)
	}
}

// joinRow joins a row's visible cells, padded to the block's widths, with no trailing blanks.
func joinRow(r row, w [numCols]int, limit int) cell {
	last := 0
	for c := range numCols {
		if w[c] > 0 && r.cells[c].width() > 0 {
			last = c
		}
	}
	var line cell
	for c := 0; c <= last; c++ {
		if w[c] == 0 {
			continue
		}
		if len(line) > 0 {
			line = append(line, seg{colSep, plain})
		}
		cl := clip(r.cells[c], w[c])
		pad := seg{strings.Repeat(" ", w[c]-cl.width()), plain}
		if rightAligned[c] {
			line = append(append(line, pad), cl...)
		} else if c < last {
			line = append(append(line, cl...), pad)
		} else {
			line = append(line, cl...)
		}
	}
	if limit > 0 {
		line = clip(line, limit)
	}
	return line
}

func tokensText(d *subagents.Dispatch) string {
	if d.Usage.InputTokens == 0 && d.Usage.OutputTokens == 0 {
		return ""
	}
	return "↑" + compact(d.Usage.InputTokens) + " ↓" + compact(d.Usage.OutputTokens)
}

// compact writes a count as 999, 1.2k, 74.9k, 120k or 3.4M.
func compact(n int64) string {
	if n < 1000 {
		return strconv.FormatInt(max(n, 0), 10)
	}
	v, unit := float64(n), ""
	for _, u := range []string{"k", "M", "B"} {
		v, unit = v/1000, u
		if v < 999.95 {
			break
		}
	}
	if v >= 99.95 {
		return strconv.FormatFloat(v, 'f', 0, 64) + unit
	}
	return strconv.FormatFloat(v, 'f', 1, 64) + unit
}

// ageText is the time since the dispatch started: 42s, 3m, 2h, 4d; empty when the record has no start time.
func ageText(d *subagents.Dispatch, now time.Time) string {
	if d.Time.IsZero() {
		return ""
	}
	age := max(0, now.Sub(d.Time))
	switch {
	case age < time.Minute:
		return strconv.Itoa(int(age/time.Second)) + "s"
	case age < time.Hour:
		return strconv.Itoa(int(age/time.Minute)) + "m"
	case age < 24*time.Hour:
		return strconv.Itoa(int(age/time.Hour)) + "h"
	}
	return strconv.Itoa(int(age/(24*time.Hour))) + "d"
}

// elapsedText is the run time to the second; a running dispatch counts up to now.
func elapsedText(d *subagents.Dispatch, now time.Time) string {
	elapsed := time.Duration(d.DurationMS) * time.Millisecond
	if d.Status == status.DispatchRunning {
		elapsed = 0
		if !d.Time.IsZero() {
			elapsed = max(0, now.Sub(d.Time))
		}
	}
	secs := int(elapsed / time.Second)
	h, m, s := secs/3600, secs/60%60, secs%60
	switch {
	case h > 0:
		return fmt.Sprintf("%dh%02dm%02ds", h, m, s)
	case m > 0:
		return fmt.Sprintf("%dm%02ds", m, s)
	}
	return strconv.Itoa(s) + "s"
}
