// Package ansi holds rank-0 terminal helpers: TTY detection, colour policy, escape stripping, styles and tables.
package ansi

import (
	"io"
	"os"
	"strings"
	"unicode/utf8"
)

const esc = 0x1b

// IsTTY reports whether w is an *os.File attached to a character device; stdlib only, no cgo or x/term.
func IsTTY(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok || f == nil {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

// ColorEnabled applies the colour policy: NO_COLOR wins, then CLICOLOR_FORCE/FORCE_COLOR, then TERM=dumb, then IsTTY.
func ColorEnabled(w io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	if forced("CLICOLOR_FORCE") || forced("FORCE_COLOR") {
		return true
	}
	if os.Getenv("TERM") == "dumb" {
		return false
	}
	return IsTTY(w)
}

// forced treats any non-empty value except "0" and "false" as a request to force colour.
func forced(name string) bool {
	v := os.Getenv(name)
	return v != "" && v != "0" && v != "false"
}

// Strip removes CSI (incl. SGR), OSC and two-byte ESC sequences, leaving only printable text.
func Strip(s string) string {
	for len(s) > 0 && s[0] == esc {
		s = s[escLen(s, 0):]
	}
	i := strings.IndexByte(s, esc)
	if i < 0 {
		return s
	}
	end := i + escLen(s, i)
	if end == len(s) {
		return s[:i]
	}
	var out strings.Builder
	out.Grow(len(s))
	for i >= 0 {
		out.WriteString(s[:i])
		s = s[end:]
		i = strings.IndexByte(s, esc)
		if i >= 0 {
			end = i + escLen(s, i)
		}
	}
	out.WriteString(s)
	return out.String()
}

// VisibleLen is the rune count of s once escape sequences are removed.
func VisibleLen(s string) int {
	return utf8.RuneCountInString(Strip(s))
}

func hasEsc(s string) bool {
	return strings.IndexByte(s, esc) >= 0
}

// escLen is the byte length of the escape at i (0 if none); unterminated ones consume the rest of s.
func escLen(s string, i int) int {
	if s[i] != esc {
		return 0
	}
	if i+1 >= len(s) {
		return 1
	}
	switch s[i+1] {
	case '[':
		return csiLen(s, i)
	case ']':
		return oscLen(s, i)
	default:
		return 2
	}
}

// csiLen scans ESC '[' parameter/intermediate bytes up to a final byte in 0x40..0x7E.
func csiLen(s string, i int) int {
	for j := i + 2; j < len(s); j++ {
		if c := s[j]; c >= 0x40 && c <= 0x7e {
			return j - i + 1
		}
	}
	return len(s) - i
}

// oscLen scans ESC ']' up to BEL or the ST terminator ESC '\'.
func oscLen(s string, i int) int {
	for j := i + 2; j < len(s); j++ {
		if s[j] == 0x07 {
			return j - i + 1
		}
		if s[j] == esc && j+1 < len(s) && s[j+1] == '\\' {
			return j - i + 2
		}
	}
	return len(s) - i
}
