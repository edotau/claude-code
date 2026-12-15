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
	// Theme paints the header across its gradient and dims the rule; the zero Theme leaves the table plain.
	Theme Theme
}

// Render returns the table: header, dash rule, then rows, each line newline-terminated without trailing spaces.
func (t Table) Render() string {
	n := t.columnCount()
	if n == 0 {
		return ""
	}
	rows := t.normalised(n)
	widths := fitWidths(measure(rows, n), t.maxWidth(), t.Keep)
	buf := make([]byte, 0, len(rows)*(sumWidths(widths)+len(columnGap)*(n-1)+1))
	for i, row := range rows {
		if i == 0 && len(t.Columns) > 0 {
			buf = writeRow(buf, row, widths, t.headerPaint(n))
			buf = writeRule(buf, widths, t.Theme)
			continue
		}
		buf = writeRow(buf, row, widths, nil)
	}
	return string(buf)
}

func sumWidths(widths []int) int {
	total := 0
	for _, w := range widths {
		total += w
	}
	return total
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

// flatten skips the replacer, which allocates even without a match, when the cell holds no line break or tab.
func flatten(cell string) string {
	if !strings.ContainsAny(cell, "\r\n\t") {
		return cell
	}
	return cellFlattener.Replace(cell)
}

func cleanRow(row []string, n int) []string {
	cells := make([]string, n)
	for i := 0; i < n && i < len(row); i++ {
		cells[i] = flatten(row[i])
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

// headerPaint colours header cell i at its column's position on the ramp.
func (t Table) headerPaint(n int) func(i int, cell string) string {
	last := float64(max(n-1, 1))
	return func(i int, cell string) string { return t.Theme.At(float64(i)/last, cell) }
}

// writeRow appends the row with each cell padded to its column and trailing spaces trimmed; paint, when set, colours
// the cell text after its width is taken.
func writeRow(buf []byte, row []string, widths []int, paint func(i int, cell string) string) []byte {
	start := len(buf)
	for i, cell := range row {
		if i > 0 {
			buf = append(buf, columnGap...)
		}
		cell = truncateVisible(cell, widths[i])
		pad := max(0, widths[i]-VisibleLen(cell))
		if paint != nil {
			cell = paint(i, cell)
		}
		buf = append(buf, cell...)
		for range pad {
			buf = append(buf, ' ')
		}
	}
	for len(buf) > start && buf[len(buf)-1] == ' ' {
		buf = buf[:len(buf)-1]
	}
	return append(buf, '\n')
}

func writeRule(buf []byte, widths []int, theme Theme) []byte {
	for i, w := range widths {
		if i > 0 {
			buf = append(buf, columnGap...)
		}
		buf = append(buf, theme.Dim(strings.Repeat("-", w))...)
	}
	return append(buf, '\n')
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
