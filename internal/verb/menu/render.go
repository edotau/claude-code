package menu

import (
	"io"
	"strings"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/textx"
)

const (
	// MaxWidth is the hard upper bound on rendered menu line width.
	MaxWidth  = 80
	minWidth  = 20
	rowIndent = "  "
	colGap    = "  "
)

var lineFlattener = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ")

// Render formats items as a grouped menu within width columns (capped at 80) using ansi.Theme.
func Render(items []Item, width int, color bool) string {
	theme := ansi.Theme{Enabled: color, Palette: ansi.DefaultPalette()}
	return RenderWithTheme(items, width, theme)
}

// RenderWithTheme formats items as a grouped menu using the supplied ansi.Theme.
func RenderWithTheme(items []Item, width int, theme ansi.Theme) string {
	sections := ByGroup(items)
	if len(sections) == 0 {
		return ""
	}
	limit := clampWidth(width)
	cmdWidth := commandWidth(items, limit)
	last, row := float64(max(len(items)-1, 1)), 0 // each command takes its row's colour down the gradient
	var b strings.Builder
	for i, sec := range sections {
		if i > 0 {
			b.WriteByte('\n')
		}
		heading := textx.Truncate(cleanText(sec.Name), limit)
		b.WriteString(theme.Heading(heading))
		b.WriteByte('\n')
		for _, item := range sec.Items {
			writeMenuRow(&b, item, cmdWidth, limit, theme.Pin(float64(row)/last))
			row++
		}
	}
	return b.String()
}

// Write renders items to w using w's detected color policy and width capped at 80 columns.
func Write(w io.Writer, items []Item, width int) error {
	if w == nil {
		return nil
	}
	theme := ansi.ThemeFor(w)
	_, err := io.WriteString(w, RenderWithTheme(items, width, theme))
	return err
}

func clampWidth(width int) int {
	if width <= 0 || width > MaxWidth {
		return MaxWidth
	}
	if width < minWidth {
		return minWidth
	}
	return width
}

func commandWidth(items []Item, limit int) int {
	width := 4
	for _, item := range items {
		n := utf8.RuneCountInString(cleanText(item.Command))
		if n > width {
			width = n
		}
	}
	maxCmd := max(4, (limit-len(rowIndent)-len(colGap))/2)
	if width > maxCmd {
		return maxCmd
	}
	return width
}

func writeMenuRow(b *strings.Builder, item Item, cmdWidth, limit int, theme ansi.Theme) {
	cmd := textx.Truncate(cleanText(item.Command), cmdWidth)
	summary := cleanText(item.Summary)
	if summary == "" {
		b.WriteString(rowIndent)
		b.WriteString(theme.Cyan(cmd))
		b.WriteByte('\n')
		return
	}
	cmdRunes := utf8.RuneCountInString(cmd)
	pad := strings.Repeat(" ", max(0, cmdWidth-cmdRunes))
	summaryLimit := max(1, limit-len(rowIndent)-cmdWidth-len(colGap))
	summary = textx.Truncate(summary, summaryLimit)
	b.WriteString(rowIndent)
	b.WriteString(theme.Cyan(cmd))
	b.WriteString(pad)
	b.WriteString(colGap)
	b.WriteString(summary)
	b.WriteByte('\n')
}

func cleanText(s string) string {
	return strings.TrimSpace(lineFlattener.Replace(s))
}
