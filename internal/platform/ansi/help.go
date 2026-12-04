package ansi

import "strings"

// descIndent is the column from which an indented help line is a description, not a row label.
const descIndent = 6

// Help paints plain help text (heads swept, row labels down the ramp, descriptions dim); lines with escapes stay.
func (t Theme) Help(text string) string {
	if !t.Enabled {
		return text
	}
	lines := strings.Split(text, "\n")
	rows := 0
	for _, l := range lines {
		if isHelpRow(l) {
			rows++
		}
	}
	last, row := float64(max(rows-1, 1)), 0
	for i, l := range lines {
		if isHelpRow(l) && !hasEsc(l) {
			indent, label, rest := splitHelpRow(l)
			lines[i] = indent + t.At(float64(row)/last, label) + rest
			row++
			continue
		}
		lines[i] = t.helpLine(l)
	}
	return strings.Join(lines, "\n")
}

// helpLine paints one line that is not a row: a head, a usage line or a description.
func (t Theme) helpLine(l string) string {
	switch {
	case hasEsc(l):
		return l
	case isHelpHead(l):
		return t.Heading(l)
	case isUsageLine(l):
		return t.Bold(l[:len("usage:")]) + t.usageCommand(l[len("usage:"):])
	case leadingSpaces(l) >= descIndent && !strings.HasPrefix(strings.TrimSpace(l), "claude-code"):
		return t.Dim(l)
	}
	return l
}

// usageCommand sweeps the command words of a usage line and leaves its arguments, from the first [ or <, plain.
func (t Theme) usageCommand(rest string) string {
	cut := strings.IndexAny(rest, "[<")
	if cut < 0 {
		cut = len(rest)
	}
	return t.Sweep(rest[:cut]) + rest[cut:]
}

func leadingSpaces(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }

func isUsageLine(l string) bool {
	return len(l) >= len("usage:") && strings.EqualFold(l[:len("usage:")], "usage:")
}

// isHelpRow is an indented line short of descIndent: a command, subcommand or flag row.
func isHelpRow(l string) bool {
	n := leadingSpaces(l)
	return n > 0 && n < descIndent && n < len(l)
}

// isHelpHead is an unindented line that ends in a colon or has no lower-case letter ("FLAGS", "Subcommands:").
func isHelpHead(l string) bool {
	if l == "" || l[0] == ' ' || isUsageLine(l) {
		return false
	}
	if strings.HasSuffix(l, ":") {
		return !strings.Contains(l, " ") || len(l) < 40
	}
	return strings.ToUpper(l) == l && strings.ContainsAny(l, "ABCDEFGHIJKLMNOPQRSTUVWXYZ")
}

// splitHelpRow cuts a row into indent, label and the rest: a flag label runs to the first double space, else one word.
func splitHelpRow(l string) (indent, label, rest string) {
	n := leadingSpaces(l)
	indent, body := l[:n], l[n:]
	sep := " "
	if strings.HasPrefix(body, "-") {
		sep = "  "
	}
	if cut := strings.Index(body, sep); cut > 0 {
		return indent, body[:cut], body[cut:]
	}
	return indent, body, ""
}
