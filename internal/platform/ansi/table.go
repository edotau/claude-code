package ansi

import (
	"io"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	defaultMaxWidth = 80
	columnGap       = "  "
	minColumnWidth  = 3
	ellipsis        = "…"
)

// Table renders a fixed-width, left-aligned column table; output depends only on its fields.
type Table struct {
	Columns  []string
	Rows     [][]string
	MaxWidth int
	// Keep lists columns trimmed only after every other column is at its minimum width.
	Keep []int
}

// Render returns the table: header, dash rule, then rows, each line newline-terminated without trailing spaces.
func (t Table) Render() string {
	n := t.columnCount()
	if n == 0 {
		return ""
	}
	rows := t.normalised(n)
	widths := fitWidths(measure(rows, n), t.maxWidth(), t.Keep)
	var b strings.Builder
	for i, row := range rows {
		writeRow(&b, row, widths)
		if i == 0 && len(t.Columns) > 0 {
			writeRule(&b, widths)
		}
	}
	return b.String()
}

// WriteTo writes Render() to w, satisfying io.WriterTo.
func (t Table) WriteTo(w io.Writer) (int64, error) {
	n, err := io.WriteString(w, t.Render())
	return int64(n), err
}

func (t Table) maxWidth() int {
	if t.MaxWidth <= 0 {
		return defaultMaxWidth
	}
	return t.MaxWidth
}

func (t Table) columnCount() int {
	n := len(t.Columns)
	for _, row := range t.Rows {
		n = max(n, len(row))
	}
	return n
}

// normalised pads ragged rows to n cells and flattens line breaks and tabs so each record stays on one line.
func (t Table) normalised(n int) [][]string {
	out := make([][]string, 0, len(t.Rows)+1)
	if len(t.Columns) > 0 {
		out = append(out, cleanRow(t.Columns, n))
	}
	for _, row := range t.Rows {
		out = append(out, cleanRow(row, n))
	}
	return out
}

var cellFlattener = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ")

func cleanRow(row []string, n int) []string {
	cells := make([]string, n)
	for i := 0; i < n && i < len(row); i++ {
		cells[i] = cellFlattener.Replace(row[i])
	}
	return cells
}

func measure(rows [][]string, n int) []int {
	widths := make([]int, n)
	for _, row := range rows {
		for i, cell := range row {
			widths[i] = max(widths[i], VisibleLen(cell))
		}
	}
	return widths
}

// fitWidths trims the widest column (lowest index wins ties) until the table fits or all hit minColumnWidth;
// kept columns are only trimmed once the others are at the minimum.
func fitWidths(widths []int, limit int, keep []int) []int {
	avail := limit - len(columnGap)*(len(widths)-1)
	total := 0
	for _, w := range widths {
		total += w
	}
	for _, protect := range []bool{true, false} {
		for total > avail {
			idx := widest(widths, keep, protect)
			if idx < 0 || widths[idx] <= minColumnWidth {
				break
			}
			widths[idx]--
			total--
		}
	}
	return widths
}

// widest returns the widest column, skipping kept columns while protect is set; -1 when none qualifies.
func widest(widths []int, keep []int, protect bool) int {
	idx := -1
	for i, w := range widths {
		if protect && slices.Contains(keep, i) {
			continue
		}
		if idx < 0 || w > widths[idx] {
			idx = i
		}
	}
	return idx
}
func writeRow(b *strings.Builder, row []string, widths []int) {
	var line strings.Builder
	for i, cell := range row {
		if i > 0 {
			line.WriteString(columnGap)
		}
		cell = truncateVisible(cell, widths[i])
		line.WriteString(cell)
		line.WriteString(strings.Repeat(" ", max(0, widths[i]-VisibleLen(cell))))
	}
	b.WriteString(strings.TrimRight(line.String(), " "))
	b.WriteByte('\n')
}

func writeRule(b *strings.Builder, widths []int) {
	parts := make([]string, len(widths))
	for i, w := range widths {
		parts[i] = strings.Repeat("-", w)
	}
	b.WriteString(strings.Join(parts, columnGap))
	b.WriteByte('\n')
}

// truncateVisible keeps escapes intact and appends a reset after any, so a cut-off colour cannot bleed onward.
func truncateVisible(s string, width int) string {
	if VisibleLen(s) <= width {
		return s
	}
	keep := width - 1
	var b strings.Builder
	sawEsc := false
	for i := 0; i < len(s); {
		if n := escLen(s, i); n > 0 {
			b.WriteString(s[i : i+n])
			sawEsc = true
			i += n
			continue
		}
		if keep <= 0 {
			break
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		b.WriteString(s[i : i+size])
		keep--
		i += size
	}
	if width > 0 {
		b.WriteString(ellipsis)
	}
	if sawEsc {
		b.WriteString(reset)
	}
	return b.String()
}
