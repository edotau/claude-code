// Package textx holds rank-0 text helpers: frontmatter, wrapping, short formatting, tokenising and secret-safe output.
package textx

import "strings"

const fence = "---"

// SplitFrontmatter returns the text between leading "---" fences and the rest; no closing fence means all body.
func SplitFrontmatter(raw string) (fm string, body string, hasFM bool) {
	src := strings.TrimPrefix(raw, "\ufeff")
	first, rest, ok := strings.Cut(src, "\n")
	if !ok || fenceLine(first) != fence {
		return "", raw, false
	}
	start := len(src) - len(rest)
	for pos := start; pos < len(src); {
		line, next, more := strings.Cut(src[pos:], "\n")
		if fenceLine(line) == fence {
			fm = strings.TrimSuffix(strings.TrimSuffix(src[start:pos], "\n"), "\r")
			return fm, next, true
		}
		if !more {
			break
		}
		pos = len(src) - len(next)
	}
	return "", raw, false
}

// fenceLine drops the "\r" of CRLF input and trailing blanks so "--- \r" still counts as a fence.
func fenceLine(s string) string {
	return strings.TrimRight(s, " \t\r")
}
