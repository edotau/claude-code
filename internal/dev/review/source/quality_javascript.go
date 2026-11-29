package source

import (
	"regexp"
	"strings"
	"sync"
)

// jsCode blanks literals and comments without moving source offsets or newlines.
func jsCode(content string) string {
	code := []byte(content)
	for i := 0; i < len(content); i++ {
		end := jsLiteralEnd(content, i)
		if end == i {
			continue
		}
		for j := i; j < end; j++ {
			if code[j] != '\n' {
				code[j] = ' '
			}
		}
		i = end - 1
	}
	return string(code)
}

func jsLiteralEnd(s string, i int) int {
	if strings.HasPrefix(s[i:], "//") {
		if n := strings.IndexByte(s[i:], '\n'); n >= 0 {
			return i + n
		}
		return len(s)
	}
	if strings.HasPrefix(s[i:], "/*") {
		if n := strings.Index(s[i+2:], "*/"); n >= 0 {
			return i + n + 4
		}
		return len(s)
	}
	if s[i] == '/' && jsRegexStart(s[:i]) {
		return jsRegexEnd(s, i)
	}
	if s[i] == '`' {
		return jsTemplateEnd(s, i)
	}
	if s[i] == '\'' || s[i] == '"' {
		return jsStringEnd(s, i)
	}
	return i
}

func jsStringEnd(s string, i int) int {
	for j := i + 1; j < len(s); j++ {
		switch s[j] {
		case '\\':
			j++
		case s[i]:
			return j + 1
		}
	}
	return len(s)
}

// jsFunctionBody ends a block at its matching brace and an expression at its statement boundary.
func jsFunctionBody(code string, start int) string {
	body := strings.TrimLeft(code[start:], " \t\r\n")
	if strings.HasPrefix(body, ":") {
		if n := strings.IndexByte(body, '{'); n >= 0 {
			body = body[n:]
		}
	}
	if !strings.HasPrefix(body, "{") {
		return code[start : start+jsExpressionEnd(code[start:])]
	}
	open := len(code) - len(body)
	depth := 0
	for i := open; i < len(code); i++ {
		switch code[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return code[start : i+1]
			}
		}
	}
	return code[start:]
}

// jsScan is content with JS/TS literals and comments blanked (offsets kept); other languages pass through.
func jsScan(content, language string) string {
	if language == "javascript" || language == "typescript" {
		return jsCode(content)
	}
	return content
}

// jsClassBody is the braced class body after the name in literal-blanked code, or "" when it has none.
func jsClassBody(code string, nameEnd int) string {
	depth, parens := 0, 0 // depth nests <> and {} (generics, constraints); parens nests () of extends calls
	for i := nameEnd; i < len(code); i++ {
		if depth == 0 && parens == 0 && code[i] == '{' {
			return jsFunctionBody(code, i)
		}
		if depth == 0 && parens == 0 && code[i] == ';' {
			return ""
		}
		switch code[i] {
		case '(':
			parens++
		case ')':
			parens = max(0, parens-1)
		default:
			depth = max(0, depth+jsHeaderDelta(code, i, parens > 0))
		}
	}
	return ""
}

// jsHeaderDelta is the <>/{} nesting change of the header byte at i; inside parens < and > are operators.
func jsHeaderDelta(code string, i int, inParens bool) int {
	switch code[i] {
	case '{':
		return 1
	case '<':
		if !inParens {
			return 1
		}
	case '}':
		return -1
	case '>':
		if !inParens && code[i-1] != '=' {
			return -1
		}
	}
	return 0
}

var jsMemberPattern = sync.OnceValue(func() *regexp.Regexp {
	const lead = `(?m)(?:^|[{};])\s*(?:(?:static|async|get|set|public|private|protected|readonly|override|declare)\s+)*`
	const method = `\*?\s*#?[\w$]+\s*(?:<[^>]*>)?\s*\([^)]*\)\s*(?::[^{;=]*)?\{`
	const arrowField = `#?[\w$]+\s*[?!]?\s*(?::[^=;{]*)?=\s*(?:async\s+)?(?:\([^)]*\)|[\w$]+)\s*(?::[^=;{]*)?=>`
	return regexp.MustCompile(lead + `(?:` + method + `|` + arrowField + `)`)
})

// jsMethodCount counts member definitions at the top level of a braced class body; nested blocks collapse to {}.
func jsMethodCount(body string) int {
	var top strings.Builder
	depth := 0
	for i := range len(body) {
		c := body[i]
		if c == '}' {
			depth--
		}
		if depth <= 1 {
			top.WriteByte(c)
		}
		if c == '{' {
			depth++
		}
	}
	return len(jsMemberPattern().FindAllString(top.String(), -1))
}

func jsExpressionEnd(code string) int {
	depth := 0
	for i := range len(code) {
		switch code[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth == 0 {
				return i
			}
			depth--
		case ';', ',', '\n':
			if depth == 0 {
				return i
			}
		}
	}
	return len(code)
}

func jsRegexStart(before string) bool {
	before = strings.TrimRight(before, " \t\r\n")
	if before == "" {
		return true
	}
	if strings.ContainsRune("(=:[,!&|?{;", rune(before[len(before)-1])) {
		return true
	}
	return strings.HasSuffix(before, "return") || strings.HasSuffix(before, "=>")
}

func jsRegexEnd(s string, start int) int {
	inClass := false
	for i := start + 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '[':
			inClass = true
		case ']':
			inClass = false
		case '/':
			if !inClass {
				return i + 1
			}
		case '\n':
			return start
		}
	}
	return start
}

func jsTemplateEnd(s string, start int) int {
	for i := start + 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '`':
			return i + 1
		case '$':
			if strings.HasPrefix(s[i:], "${") {
				i = jsInterpolationEnd(s, i+2) - 1
			}
		}
	}
	return len(s)
}

func jsInterpolationEnd(s string, start int) int {
	depth := 1
	for i := start; i < len(s); i++ {
		if end := jsLiteralEnd(s, i); end > i {
			i = end - 1
			continue
		}
		switch s[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return len(s)
}
