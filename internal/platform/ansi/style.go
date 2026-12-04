package ansi

// Style is an SGR parameter list such as "1;32"; the empty Style paints nothing.
type Style string

const reset = "\x1b[0m"

// Paint wraps s in the style's SGR codes only when enabled, so disabled output stays byte-identical to s.
func (st Style) Paint(s string, enabled bool) string {
	if !enabled || st == "" || s == "" {
		return s
	}
	return "\x1b[" + string(st) + "m" + s + reset
}
