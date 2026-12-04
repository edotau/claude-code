package textx

import (
	"strings"
	"unicode/utf8"
)

// Wrap greedily wraps text to width runes per line; see WrapIndent.
func Wrap(text string, width int) string {
	return WrapIndent(text, width, 0)
}

// WrapIndent wraps each source line alone so newlines survive; width counts indent and the line's own lead.
func WrapIndent(text string, width, indent int) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	pad := strings.Repeat(" ", max(0, indent))
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		out = append(out, wrapLine(line, width, pad)...)
	}
	return strings.Join(out, "\n")
}

func wrapLine(line string, width int, pad string) []string {
	words := strings.Fields(line)
	if len(words) == 0 {
		return []string{""}
	}
	if width <= 0 {
		return []string{pad + strings.TrimRight(line, " \t")}
	}
	prefix := pad + line[:len(line)-len(strings.TrimLeft(line, " \t"))]
	avail := max(1, width-utf8.RuneCountInString(prefix))
	var out []string
	cur, curLen := words[0], utf8.RuneCountInString(words[0])
	for _, w := range words[1:] {
		wl := utf8.RuneCountInString(w)
		if curLen+1+wl > avail {
			out = append(out, prefix+cur)
			cur, curLen = w, wl
			continue
		}
		cur += " " + w
		curLen += 1 + wl
	}
	return append(out, prefix+cur)
}
