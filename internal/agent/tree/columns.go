// columns.go lays the tree's rows out so each level's fields start in the same column on every row.

package tree

import (
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/cli/ui/ansi"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// Row levels: each level pads its columns to the widest cell among the rows of that level in one render.
const (
	levelFree     = iota // a single text cell: repo headers, phase lines, blank separators
	levelSession         // label state age branch | title
	levelRun             // "workflow <name>" state age | id
	levelSubagent        // marker type model ↑in ↓out total age idle | description
	levelDispatch        // marker agent model·route ↑in ↓out since elapsed, no text
	levelJob             // the same cells as levelDispatch, for the machine-wide list
	levelCount
)

// jobCols are a dispatch row's columns: marker, agent, model, provider, profile, ↑in, ↓out, since, elapsed.
var jobCols = []col{{}, {max: 18}, {fit: true}, {}, {}, {right: true}, {right: true}, {right: true}, {right: true}}

// tokIn is the ↑in token column; ↓out follows it.
const tokIn = 5

// col shapes one fixed column; the last cell of every row is free text, clipped to the width and never padded.
type col struct {
	right    bool // right-aligned: numbers and durations
	max      int  // widest the column may grow on a terminal; 0 = unlimited
	optional bool // dropped for the whole level when keeping it would leave the text under minText
	fit      bool // a model id: whole unless the text would fall under minFitText, then clipped with an ellipsis
}

// levelCols holds the fixed columns per level; the cells of a row are these columns, then the text.
var levelCols = [levelCount][]col{
	levelSession:  {{max: 20}, {}, {right: true}, {max: 12}, {right: true}},
	levelRun:      {{}, {}, {right: true}},
	levelSubagent: {{}, {max: 10}, {fit: true}, {right: true}, {right: true}, {right: true}, {right: true, optional: true}, {right: true, optional: true}},
	levelDispatch: jobCols,
	levelJob:      jobCols,
}

// noText marks the levels whose rows end in their last fixed column, with an empty text cell.
var noText = [levelCount]bool{levelDispatch: true, levelJob: true}

// levelIndent is the left indent of each level's rows.
var levelIndent = [levelCount]int{levelSession: 2, levelRun: 4, levelSubagent: 4, levelDispatch: 6, levelJob: 2}

// minText is the room the text must keep on a terminal before an optional column is dropped.
const minText = 24

// minFitText is the text a fit column leaves, and minFitWidth the narrowest it is clipped to.
const (
	minFitText  = 8
	minFitWidth = 8
)

// gap separates the columns of a row, and the last column from the text.
const gap = "  "

type row struct {
	level, indent int
	cells         []string
	hot           uint8  // bit c set: fixed cell c is painted when the layout is rendered with a paint
	tint          string // SGR code for the marker glyph, applied only when the layout is painted
	sel           bool   // the interactive selection: painted with the minimal selection highlight
	head          bool   // column names: sized by the data rows, clipped to them
	section       bool   // section heading (repo path or active dispatches summary)
	active        bool   // belongs to the active section; inactive rows stay uncolored so active work stands out
}

// layout collects rows in print order so column widths can be measured across a whole level before any line is built.
type layout struct {
	rows   []row
	active bool // rows added now belong to the active section, the only one mark paints
}

func (l *layout) add(level int, cells ...string) {
	l.rows = append(l.rows, row{level: level, indent: levelIndent[level], cells: cells, active: l.active})
}

// mark makes the cells in bits of the last row hot when it sits in the active section and on is true.
func (l *layout) mark(on bool, bits uint8) {
	if on && l.active {
		l.rows[len(l.rows)-1].hot = bits
	}
}

// sep adds a blank row unless the layout is empty or already ends in one.
func (l *layout) sep() {
	if n := len(l.rows); n > 0 && (l.rows[n-1].level != levelFree || l.rows[n-1].cells[0] != "") {
		l.free(0, "")
	}
}

// selectLast selects the last row when sel is true.
func (l *layout) selectLast(sel bool) { l.rows[len(l.rows)-1].sel = sel }

func (l *layout) free(indent int, text string) {
	l.rows = append(l.rows, row{level: levelFree, indent: indent, cells: []string{text}, active: l.active})
}

// heading adds a top-level section header row (repo path or active dispatches summary).
func (l *layout) heading(text string) {
	l.rows = append(l.rows, row{level: levelFree, indent: 0, cells: []string{text}, section: true, active: l.active})
}

// lines builds one line per row, clipped to width (0 = whole); it clips the rows' cells in place, so call it once.
func (l *layout) lines(width int, paint string) []string {
	rows := l.capped(width)
	widths := levelWidths(slices.DeleteFunc(slices.Clone(rows), func(r row) bool { return r.head }))
	dropOptional(widths, width)
	fitModels(rows, widths, width)
	if width > 0 {
		for level := range levelCols {
			if noText[level] {
				fitDispatch(rows, widths, level, width)
			}
		}
	}
	pal := paletteFor(paint)
	out := make([]string, len(rows))
	for i, r := range rows {
		ws := rowWidths(r, widths[r.level], width)
		if r.sel {
			out[i] = renderSelected(r, ws, width, pal)
			continue
		}
		out[i] = r.line(ws, width, pal.active(r.active))
	}
	return out
}

// rowWidths reclaims the empty subtree-total slot on narrow subagent leaf rows.
func rowWidths(r row, ws []int, width int) []int {
	if r.level != levelSubagent || r.cells[5] != "" || width <= 0 || width-prefixWidth(ws, r.indent) >= minText {
		return ws
	}
	leaf := slices.Clone(ws)
	leaf[5] = 0
	return leaf
}

// renderSelected renders the dashboard's selected row on the minimal highlight surface (reverse video if plain).
func renderSelected(r row, ws []int, width int, pal tuiPalette) string {
	plain := r.line(ws, width, tuiPalette{})
	if pal.on {
		if width > 0 {
			plain = textutil.PadCells(plain, width, false)
		}
		return pal.sel + plain + ansi.Reset
	}
	return "\x1b[7m" + plain + "\x1b[27m"
}

// capped returns rows whose fixed cells are clipped to their column's max, for a terminal only.
func (l *layout) capped(width int) []row {
	out := l.rows
	for i, r := range out {
		for c, k := range levelCols[r.level] {
			if width > 0 && k.max > 0 {
				out[i].cells[c] = textutil.TruncateCells(r.cells[c], k.max, "…")
			}
		}
	}
	return out
}

// levelWidths is each level's widest cell per fixed column, in display cells.
func levelWidths(rows []row) [levelCount][]int {
	var ws [levelCount][]int
	for level, cols := range levelCols {
		ws[level] = make([]int, len(cols))
	}
	for _, r := range rows {
		for c := range levelCols[r.level] {
			ws[r.level][c] = max(ws[r.level][c], textutil.DisplayWidth(r.cells[c]))
		}
	}
	return ws
}

// dropOptional zeroes an optional column's width, which hides it, when the level's text would get under minText.
func dropOptional(ws [levelCount][]int, width int) {
	if width <= 0 {
		return
	}
	for level, cols := range levelCols {
		for c, k := range cols {
			if k.optional && ws[level][c] > 0 && width-prefixWidth(ws[level], levelIndent[level]) < minText {
				ws[level][c] = 0
			}
		}
	}
}

// fitModels clips a level's fit column, cells and width, so its text keeps minFitText columns when it can.
func fitModels(rows []row, ws [levelCount][]int, width int) {
	if width <= 0 {
		return
	}
	for level, cols := range levelCols {
		if noText[level] {
			continue
		}
		for c, k := range cols {
			over := minFitText - (width - prefixWidth(ws[level], levelIndent[level]))
			if !k.fit || ws[level][c] == 0 || over <= 0 {
				continue
			}
			ws[level][c] = max(ws[level][c]-over, min(minFitWidth, ws[level][c]))
			for i, r := range rows {
				if r.level == level {
					rows[i].cells[c] = textutil.TruncateCells(r.cells[c], ws[level][c], "…")
				}
			}
		}
	}
}

// Dispatch columns by index: the marker and elapsed stay whole, the rest share what is left.
const (
	colAgent = 1
	colModel = 2
	colProv  = 3
	colProf  = 4
	colSince = 7
	minAgent = 2
)

// fitDispatch fits a text-less level to width, clipping the cells and zeroing the widths the budget drops.
func fitDispatch(rows []row, ws [levelCount][]int, level, width int) {
	w := ws[level]
	if fixedOver(ws, level, width) <= 0 {
		return
	}
	cur, keptIn := dispatchBudget(rows, w, level, width)
	for i, r := range rows {
		if r.level != level {
			continue
		}
		rows[i].cells[colAgent] = textutil.TruncateCells(r.cells[colAgent], cur[colAgent], "…")
		rows[i].cells[colModel] = textutil.TruncateCells(r.cells[colModel], cur[colModel], "…")
		if !keptIn {
			rows[i].cells[tokIn], rows[i].cells[tokIn+1] = "", ""
		}
	}
	copy(w, cur)
	for i, r := range rows {
		if r.level == level {
			rows[i].cells[tokIn] = textutil.TruncateCells(r.cells[tokIn], w[tokIn], "…")
		}
	}
}

// dispatchBudget spends width right to left: marker, elapsed, minimal agent and model, then the rest by priority.
func dispatchBudget(rows []row, w []int, level, width int) (cur []int, keptIn bool) {
	last := len(w) - 1
	nat := slices.Clone(w)
	cur = make([]int, len(w))
	cur[0], cur[last] = nat[0], nat[last]
	cur[colAgent], cur[colModel] = min(nat[colAgent], minAgent), min(nat[colModel], minFitWidth)
	rem := width - levelIndent[level] + len(gap)
	for _, n := range cur {
		if n > 0 {
			rem -= n + len(gap)
		}
	}
	grow := func(c int) {
		add := max(min(nat[c]-cur[c], rem), 0)
		cur[c] += add
		rem -= add
	}
	whole := func(c, n int) {
		if n > 0 && rem >= n+len(gap) {
			cur[c] = n
			rem -= n + len(gap)
		}
	}
	grow(colModel)
	grow(colAgent)
	whole(colProv, nat[colProv])
	whole(colProf, nat[colProf])
	whole(colSince, nat[colSince])
	whole(tokIn, tokInWidth(rows, level))
	if cur[tokIn] > 0 {
		whole(tokIn+1, nat[tokIn+1])
	}
	return cur, cur[tokIn] > 0
}

// tokInWidth is what the level's data rows need of the ↑in column.
func tokInWidth(rows []row, level int) int {
	natural := 0
	for _, r := range rows {
		if r.level == level && !r.head {
			natural = max(natural, textutil.DisplayWidth(r.cells[tokIn]))
		}
	}
	return natural
}

// fixedOver is how many cells a text-less level's fixed columns run past width.
func fixedOver(ws [levelCount][]int, level, width int) int {
	return prefixWidth(ws[level], levelIndent[level]) - len(gap) - width
}

// prefixWidth is the columns the indent and the visible fixed columns take, each followed by a gap.
func prefixWidth(ws []int, indent int) int {
	n := indent
	for _, w := range ws {
		if w > 0 {
			n += w + len(gap)
		}
	}
	return n
}

// line pads r's visible fixed columns to ws, then the text, and clips the whole row to width (0 = no clip).
func (r row) line(ws []int, width int, pal tuiPalette) string {
	if r.level == levelFree {
		text := r.tailText(width-r.indent, width)
		if text == "" {
			return ""
		}
		lead := strings.Repeat(" ", r.indent)
		if r.section {
			return lead + pal.styleSection(text)
		}
		return lead + pal.styleTail(levelFree, text)
	}
	if r.head {
		plain := r.plainLine(ws, width)
		return pal.wrap(pal.colHead, plain)
	}
	if width > 0 && prefixWidth(ws, r.indent) > width {
		return textutil.TruncateCells(r.plainLine(ws, width), width, "…")
	}
	var b strings.Builder
	b.WriteString(strings.Repeat(" ", r.indent))
	for c := range levelCols[r.level] {
		size := ws[c]
		if size == 0 {
			continue
		}
		r.writeCell(&b, c, size, pal)
		b.WriteString(gap)
	}
	tail := r.tailText(width-prefixWidth(ws, r.indent), width)
	if tail == "" {
		return strings.TrimRight(b.String(), " ")
	}
	b.WriteString(pal.styleTail(r.level, tail))
	return b.String()
}

// plainLine builds r without ANSI escapes, used for selection, headers and overflow truncation.
func (r row) plainLine(ws []int, width int) string {
	var b strings.Builder
	b.WriteString(strings.Repeat(" ", r.indent))
	for c := range levelCols[r.level] {
		if size := ws[c]; size > 0 {
			b.WriteString(textutil.PadCells(r.cellText(c, size), size, levelCols[r.level][c].right))
			b.WriteString(gap)
		}
	}
	b.WriteString(r.tailText(width-prefixWidth(ws, r.indent), width))
	return strings.TrimRight(b.String(), " ")
}

// tailText clips r's trailing text cell to avail on a terminal; fixed-column dispatch rows drop stubs under minFitText.
func (r row) tailText(avail, width int) string {
	text := r.cells[len(r.cells)-1]
	if width <= 0 {
		return text
	}
	if avail <= 0 || (noText[r.level] && avail < minFitText) {
		return ""
	}
	return textutil.TruncateCells(text, avail, "…")
}

// cellText is cell c; a column name is clipped to the data's width.
func (r row) cellText(c, size int) string {
	if r.head {
		return textutil.TruncateCells(r.cells[c], size, "")
	}
	return r.cells[c]
}

func (r row) writeCell(b *strings.Builder, c, size int, pal tuiPalette) {
	raw := r.cellText(c, size)
	padded := textutil.PadCells(raw, size, levelCols[r.level][c].right)
	if !pal.on {
		b.WriteString(padded)
		return
	}
	if c == 0 && (r.level == levelDispatch || r.level == levelJob || r.level == levelSubagent) {
		b.WriteString(tintGlyph(padded, pal.glyphSeq(raw)))
		return
	}
	b.WriteString(pal.wrap(pal.cellSeq(r, c, raw), padded))
}

// tintGlyph pads on plain text, then wraps the last visible glyph alone in tint.
func tintGlyph(padded, tint string) string {
	cell := strings.TrimRight(padded, " ")
	if cell == "" {
		return padded
	}
	g, n := utf8.DecodeLastRuneInString(cell)
	return cell[:len(cell)-n] + tint + string(g) + ansi.Reset + padded[len(cell):]
}
