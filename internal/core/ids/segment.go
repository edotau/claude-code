// Package ids defines every named id type and its format (standard library only).
package ids

import "strings"

// text holds the format checks the id types share; the core layer declares no package-level functions.
type text string

// isDigits reports a non-empty run of ASCII digits.
func (t text) isDigits() bool {
	for i := 0; i < len(t); i++ {
		if t[i] < '0' || t[i] > '9' {
			return false
		}
	}
	return t != ""
}

// isHex reports exactly n lower-case hex digits.
func (t text) isHex(n int) bool {
	for i := 0; i < len(t); i++ {
		c := t[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return len(t) == n
}

// isSlug reports [a-z][a-z0-9-]*, the form of a stage key, step key and ad-hoc order key.
func (t text) isSlug() bool {
	return t != "" && t[0] >= 'a' && t[0] <= 'z' && t.isWord(false)
}

// isName reports [a-z0-9][a-z0-9._-]{0,63}, the form of a lane, a chat and a dispatch's agent segment.
func (t text) isName() bool {
	return t != "" && len(t) <= 64 && t[0] != '.' && t[0] != '_' && t[0] != '-' && t.isWord(true)
}

// isWord accepts lower-case letters, digits and dashes; names also allow dots and underscores.
func (t text) isWord(name bool) bool {
	for i := 0; i < len(t); i++ {
		c := t[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && (!name || (c != '.' && c != '_')) {
			return false
		}
	}
	return true
}

// isStamp reports the UTC stamp layout 20060102T150405.000 (19 bytes).
func (t text) isStamp() bool {
	if len(t) != stampLen || t[8] != 'T' || t[15] != '.' {
		return false
	}
	return t[:8].isDigits() && t[9:15].isDigits() && t[16:].isDigits()
}

// cutLast splits around the last sep; ok is false when sep is absent.
func (t text) cutLast(sep string) (before, after text, ok bool) {
	i := strings.LastIndex(string(t), sep)
	if i < 0 {
		return t, "", false
	}
	return t[:i], t[i+len(sep):], true
}

// count parses a 1-based decimal counter with no sign and no leading zero; 0 means not a counter.
func (t text) count() int {
	if !t.isDigits() || t[0] == '0' || len(t) > 9 {
		return 0
	}
	n := 0
	for i := 0; i < len(t); i++ {
		n = n*10 + int(t[i]-'0')
	}
	return n
}

// stampLen is the byte length of a stamp.
const stampLen = len("20060102T150405.000")
