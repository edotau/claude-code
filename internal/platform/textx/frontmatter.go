// Package textx holds rank-0 text helpers: frontmatter, wrapping, short formatting, tokenising and secret-safe output.
package textx

import "strings"

const fence = "---"

// SplitFrontmatter returns the text between leading "---" fences and the rest; no closing fence means all body.
func SplitFrontmatter(raw string) (fm string, body string, hasFM bool) {
	fm, body, hasFM, _ = InspectFrontmatter(raw)
	return fm, body, hasFM
}

// InspectFrontmatter splits leading "---" YAML frontmatter and reports unclosed=true when a leading fence has no close.
func InspectFrontmatter(raw string) (fm, body string, hasFM, unclosed bool) {
	src := strings.TrimPrefix(raw, "\ufeff")
	first, rest, ok := strings.Cut(src, "\n")
	if fenceLine(first) != fence {
		return "", raw, false, false
	}
	if !ok {
		return "", raw, false, true
	}
	start := len(src) - len(rest)
	for pos := start; pos < len(src); {
		line, next, more := strings.Cut(src[pos:], "\n")
		if f := fenceLine(line); f == fence || f == "..." {
			fm = strings.TrimSuffix(strings.TrimSuffix(src[start:pos], "\n"), "\r")
			return fm, next, true, false
		}
		if !more {
			break
		}
		pos = len(src) - len(next)
	}
	return "", raw, false, true
}

// fenceLine drops the "\r" of CRLF input and trailing blanks so "--- \r" still counts as a fence.
func fenceLine(s string) string {
	return strings.TrimRight(s, " \t\r")
}

// CodeFence parses a CommonMark backtick (`) or tilde (~) fence line (at most 3 leading spaces, >= 3 marks).
func CodeFence(line string) (mark byte, count int, info string) {
	t := strings.TrimLeft(line, " ")
	if len(line)-len(t) > 3 || len(t) < 3 || (t[0] != '`' && t[0] != '~') {
		return 0, 0, ""
	}
	m := t[0]
	n := 0
	for n < len(t) && t[n] == m {
		n++
	}
	if n < 3 {
		return 0, 0, ""
	}
	return m, n, strings.TrimSpace(t[n:])
}

// FenceTracker tracks nested CommonMark fenced code blocks (backticks and tildes).
type FenceTracker struct {
	mark byte
	size int
	info string
}

// Open reports whether the tracker is currently inside an open fenced block.
func (f FenceTracker) Open() bool { return f.size > 0 }

// Info returns the opening fence's info string while inside an open fenced block.
func (f FenceTracker) Info() string { return f.info }

// Consume updates the tracker with line and reports true when line is a fence delimiter or inside an open fence.
func (f *FenceTracker) Consume(line string) bool {
	m, n, info := CodeFence(line)
	if f.size > 0 {
		if m == f.mark && n >= f.size && info == "" {
			*f = FenceTracker{}
		}
		return true
	}
	if n >= 3 {
		*f = FenceTracker{mark: m, size: n, info: info}
		return true
	}
	return false
}
