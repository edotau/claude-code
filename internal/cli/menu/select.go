package menu

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// Selection errors returned by Choose.
var (
	ErrEmptyItems    = errors.New("menu: empty item list")
	ErrNoInput       = errors.New("menu: no selection input")
	ErrInvalidChoice = errors.New("menu: invalid selection")
)

const defaultPrompt = "Select command"

// Choose renders a numbered menu to out and reads a selection from in (TTY or line-reader).
func Choose(in io.Reader, out io.Writer, prompt string, items []Item) (Item, error) {
	if len(items) == 0 {
		return Item{}, ErrEmptyItems
	}
	if in == nil {
		return Item{}, ErrNoInput
	}
	if out == nil {
		out = io.Discard
	}
	theme := ansi.ThemeFor(out)
	if _, err := io.WriteString(out, RenderNumbered(items, MaxWidth, theme)); err != nil {
		return Item{}, err
	}
	if _, err := io.WriteString(out, formatPrompt(prompt, len(items), theme)); err != nil {
		return Item{}, err
	}
	line, err := readLine(in)
	if err != nil {
		return Item{}, err
	}
	return resolveChoice(line, items)
}

// RenderNumbered renders items as a 1-indexed list within width columns using theme.
func RenderNumbered(items []Item, width int, theme ansi.Theme) string {
	if len(items) == 0 {
		return ""
	}
	limit := clampWidth(width)
	numWidth := len(strconv.Itoa(len(items)))
	cmdWidth := numberedCommandWidth(items, limit, numWidth)
	var b strings.Builder
	lastGroup := ""
	for i, item := range items {
		group := normalizeGroup(item.Group)
		if group != lastGroup {
			if i > 0 {
				b.WriteByte('\n')
			}
			heading := textx.Truncate(cleanText(group), limit)
			b.WriteString(theme.Heading(heading))
			b.WriteByte('\n')
			lastGroup = group
		}
		frac := float64(i) / float64(max(len(items)-1, 1))
		writeNumberedRow(&b, i+1, numWidth, item, cmdWidth, limit, theme.Pin(frac))
	}
	return b.String()
}

func numberedCommandWidth(items []Item, limit, numWidth int) int {
	width := 4
	for _, item := range items {
		n := utf8.RuneCountInString(cleanText(item.Command))
		if n > width {
			width = n
		}
	}
	prefixLen := len(rowIndent) + numWidth + 3 // "  [N] "
	maxCmd := max(4, (limit-prefixLen-len(colGap))/2)
	if width > maxCmd {
		return maxCmd
	}
	return width
}

func writeNumberedRow(b *strings.Builder, idx, numWidth int, item Item, cmdWidth, limit int, theme ansi.Theme) {
	numStr := fmt.Sprintf("%*d", numWidth, idx)
	badge := theme.Dim("[" + numStr + "]")
	cmd := textx.Truncate(cleanText(item.Command), cmdWidth)
	summary := cleanText(item.Summary)
	b.WriteString(rowIndent)
	b.WriteString(badge)
	b.WriteByte(' ')
	b.WriteString(theme.Cyan(cmd))
	if summary == "" {
		b.WriteByte('\n')
		return
	}
	cmdRunes := utf8.RuneCountInString(cmd)
	pad := strings.Repeat(" ", max(0, cmdWidth-cmdRunes))
	prefixLen := len(rowIndent) + numWidth + 3 + cmdWidth + len(colGap)
	summaryLimit := max(1, limit-prefixLen)
	b.WriteString(pad)
	b.WriteString(colGap)
	b.WriteString(textx.Truncate(summary, summaryLimit))
	b.WriteByte('\n')
}

func formatPrompt(prompt string, count int, theme ansi.Theme) string {
	label := cleanText(prompt)
	if label == "" {
		label = defaultPrompt
	}
	rangeHint := fmt.Sprintf("[1-%d]", count)
	return "\n" + theme.Bold(label) + " " + theme.Dim(rangeHint) + ": "
}

func readLine(in io.Reader) (string, error) {
	scanner := bufio.NewScanner(in)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return "", err
		}
		return "", ErrNoInput
	}
	return strings.TrimSpace(scanner.Text()), nil
}

func resolveChoice(input string, items []Item) (Item, error) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return Item{}, ErrNoInput
	}
	unwrapped := strings.TrimPrefix(strings.TrimSuffix(trimmed, "]"), "[")
	if idx, err := strconv.Atoi(strings.TrimSpace(unwrapped)); err == nil {
		if idx >= 1 && idx <= len(items) {
			return items[idx-1], nil
		}
		return Item{}, fmt.Errorf("%w: %q out of range 1..%d", ErrInvalidChoice, input, len(items))
	}
	if item, ok := Find(items, trimmed); ok {
		return item, nil
	}
	return Item{}, fmt.Errorf("%w: %q", ErrInvalidChoice, input)
}
