package scan

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// maxCommentRunes is the one-line comment cap from rules/quality.md.
const maxCommentRunes = 120

type commentKind int

const (
	noComment commentKind = iota
	lineComment
	strayComment
)

// commentStyle is one language's comment syntax and the lines that start a declaration a one-line doc may sit above.
type commentStyle struct {
	line   []string
	block  bool
	python bool
	raw    []string
	decl   []textx.Pattern
}

var (
	goDecl      = textx.LazyRegexp(`^(func|type|var|const|package)\b`)
	cTopDecl    = textx.LazyRegexp(`^((export|default|declare|abstract|async|public|private|protected|static|final|unsafe|pub(\([\w:]+\))?)\s+)*(function|class|interface|type|enum|const|let|var|struct|union|impl|fn|trait|mod|namespace|module|object|fun|func|record|typedef|import)\b`)
	cMethod     = textx.LazyRegexp(`^\s+([\w<>\[\],.?]+\s+)*[A-Za-z_$][\w$]*\s*(<[^>]*>)?\([^;]*\)[^;=]*\{\s*$`)
	rustFn      = textx.LazyRegexp(`^\s*(pub(\([\w:]+\))?\s+)?((async|const|unsafe|extern\s+"\w+")\s+)*fn\s`)
	pyDecl      = textx.LazyRegexp(`^\s*((async\s+)?def|class)\s|^\s*@\w`)
	shDecl      = textx.LazyRegexp(`^(function\s+[\w:-]+|[A-Za-z_][\w:-]*\s*\(\s*\))`)
	makeDecl    = textx.LazyRegexp(`^([^\s#=:][^#=:]*::?([^=]|$)|[A-Za-z_][\w.-]*\s*[?:+!]?=|(define|include|-include|ifeq|ifneq|ifdef|ifndef|export)\b)`)
	yamlDecl    = textx.LazyRegexp(`^([A-Za-z0-9_"'.$-][^:#]*:(\s|$)|---|- )`)
	tomlDecl    = textx.LazyRegexp(`^(\[|[A-Za-z0-9_"'.-]+\s*=)`)
	dockerDecl  = textx.LazyRegexp(`^[A-Z]+\s`)
	sqlDecl     = textx.LazyRegexp(`(?i)^(create|alter|drop|insert|select|with|update|delete|grant|begin|commit)\b`)
	luaDecl     = textx.LazyRegexp(`^(local\s+)?function\b|^\w+\s*=\s*function\b`)
	rbDecl      = textx.LazyRegexp(`^\s*(def|class|module)\s`)
	envDecl     = textx.LazyRegexp(`^(export\s+)?[A-Za-z_]\w*=`)
	cssDecl     = textx.LazyRegexp(`^\S.*\{\s*$`)
	controlWord = textx.LazyRegexp(`^\s*(if|else|for|while|switch|catch|with|do|try|return)\b`)
	pyControl   = textx.LazyRegexp(`^(if|elif|else|for|while|try|except|finally|with|match|case|async\s+(for|with))\b`)
	pyDocOpen   = textx.LazyRegexp(`^[rRuUbBfF]{0,2}("""|''')`)
	blockTail   = textx.LazyRegexp(`^\*(\s|/|$)`)
	directive   = textx.LazyRegexp(`^(//go:|//\s*\+build|//nolint|//lint:|//export |//line |//\s*(Output|Unordered output):|///\s*<|//\s*(eslint|@ts-|prettier-ignore|biome-ignore|istanbul|c8 )|/\*\s*(eslint|istanbul|c8 |prettier-ignore)|#!|#\s*-\*-|#\s*(noqa|type:|pylint:|pyright:|mypy:|fmt:|isort:|ruff:|pragma|shellcheck|yaml-language-server|syntax=|escape=|check=|cython:)|--\s*(name|migrate):)`)
)

var (
	cStyle    = commentStyle{line: []string{"//"}, block: true, raw: []string{"`"}, decl: []textx.Pattern{cTopDecl, cMethod, rustFn}}
	hashStyle = func(d textx.Pattern) commentStyle {
		return commentStyle{line: []string{"#"}, decl: []textx.Pattern{d}}
	}
	dockerStyle   = hashStyle(dockerDecl)
	makeStyle     = hashStyle(makeDecl)
	commentStyles = map[string]commentStyle{
		".go": {line: []string{"//"}, block: true, raw: []string{"`"}, decl: []textx.Pattern{goDecl}},
		".ts": cStyle, ".tsx": cStyle, ".js": cStyle, ".jsx": cStyle, ".mjs": cStyle, ".cjs": cStyle,
		".rs": cStyle, ".java": cStyle, ".kt": cStyle, ".swift": cStyle, ".c": cStyle, ".h": cStyle,
		".cc": cStyle, ".cpp": cStyle, ".hpp": cStyle, ".cs": cStyle, ".scala": cStyle, ".dart": cStyle,
		".py": {line: []string{"#"}, python: true, raw: []string{`"""`, `'''`}, decl: []textx.Pattern{pyDecl}},
		".sh": hashStyle(shDecl), ".bash": hashStyle(shDecl), ".zsh": hashStyle(shDecl),
		".mk": makeStyle, ".yaml": hashStyle(yamlDecl), ".yml": hashStyle(yamlDecl), ".toml": hashStyle(tomlDecl),
		".rb": hashStyle(rbDecl), ".env": hashStyle(envDecl), ".dockerfile": dockerStyle,
		".sql":  {line: []string{"--"}, block: true, decl: []textx.Pattern{sqlDecl}},
		".lua":  {line: []string{"--"}, decl: []textx.Pattern{luaDecl}},
		".css":  {block: true, decl: []textx.Pattern{cssDecl}},
		".scss": {line: []string{"//"}, block: true, decl: []textx.Pattern{cssDecl}},
	}
)

// commentCheck denies a code write that adds any comment but one line above a declaration (owner, 2026-12-14).
func (s *source) commentCheck(in event.HookInput, c call) (event.PermissionVerdict, string) {
	if c.kind != kindWrite {
		return "", ""
	}
	write, ok := in.ToolWrite()
	if !ok {
		return "", ""
	}
	for _, p := range c.paths {
		st, ok := styleFor(p)
		if !ok || strings.Contains(filepath.ToSlash(p), "/testdata/") {
			continue
		}
		if line := addedStrayComment(p, write, st); line != "" {
			return event.VerdictDeny, "a comment is one line (<= 120 chars) directly above a declaration, or the " +
				"package doc; other context goes in memory/ or docs/: " + line
		}
	}
	return "", ""
}

func styleFor(path string) (commentStyle, bool) {
	base := filepath.Base(path)
	switch {
	case base == "Makefile" || base == "GNUmakefile" || base == "makefile":
		return makeStyle, true
	case strings.HasPrefix(base, "Dockerfile") || strings.HasPrefix(base, "Containerfile"):
		return dockerStyle, true
	case strings.HasPrefix(base, ".env"):
		return commentStyles[".env"], true
	}
	st, ok := commentStyles[strings.ToLower(filepath.Ext(base))]
	return st, ok
}

// addedStrayComment is the first new line holding a comment the rule refuses; lines already in the file pass.
func addedStrayComment(path string, w event.ToolWrite, st commentStyle) string {
	old, cur, ok := postWrite(path, w)
	if !ok {
		return ""
	}
	held := make(map[string]bool, len(old))
	for _, l := range old {
		held[strings.TrimSpace(l)] = true
	}
	inString := st.stringMask(cur)
	for i, l := range cur {
		t := strings.TrimSpace(l)
		if t == "" || held[t] || inString[i] {
			continue
		}
		if !st.allowed(cur, i) {
			return t
		}
	}
	return ""
}

// postWrite is the file's lines before and after the write; an edit whose old text is missing fails open.
func postWrite(path string, w event.ToolWrite) ([]string, []string, bool) {
	raw, err := os.ReadFile(path)
	if w.Whole {
		return strings.Split(string(raw), "\n"), strings.Split(w.Content, "\n"), true
	}
	if err != nil {
		return nil, nil, false
	}
	text := string(raw)
	for _, e := range w.Edits {
		if e.Old == "" || !strings.Contains(text, e.Old) {
			return nil, nil, false
		}
		n := 1
		if e.All {
			n = -1
		}
		text = strings.Replace(text, e.Old, e.New, n)
	}
	return strings.Split(string(raw), "\n"), strings.Split(text, "\n"), true
}

// stringMask marks lines that begin inside a multi-line string, whose text is data, not comments.
func (st commentStyle) stringMask(cur []string) []bool {
	mask := make([]bool, len(cur))
	open := ""
	for i, l := range cur {
		mask[i] = open != ""
		for _, q := range st.raw {
			if open != "" && open != q {
				continue
			}
			if strings.Count(l, q)%2 == 1 {
				open = map[bool]string{true: "", false: q}[open == q]
			}
		}
	}
	return mask
}

func (st commentStyle) allowed(cur []string, i int) bool {
	t := strings.TrimSpace(cur[i])
	if st.python {
		if doc, ok := pyDocstring(cur, i); doc {
			return ok
		}
	}
	kind, text := st.comment(t)
	switch {
	case kind == noComment || directive().MatchString(text):
		return true
	case kind == strayComment:
		return false
	}
	if utf8.RuneCountInString(t) > maxCommentRunes || st.commentAt(cur, i-1) {
		return false
	}
	return st.declAt(cur, i+1) || (st.fileTop(cur, i) && !st.commentAt(cur, i+1))
}

// fileTop reports line i as the module doc: every line before it is blank or a directive such as a shebang.
func (st commentStyle) fileTop(cur []string, i int) bool {
	for _, l := range cur[:i] {
		if t := strings.TrimSpace(l); t != "" && !directive().MatchString(t) {
			return false
		}
	}
	return true
}

// comment classifies a trimmed line: a whole-line comment, a trailing or multi-line one, or none.
func (st commentStyle) comment(t string) (commentKind, string) {
	if st.block && strings.HasPrefix(t, "/*") {
		if len(t) >= 4 && strings.HasSuffix(t, "*/") && !strings.Contains(t[2:len(t)-2], "*/") {
			return lineComment, t
		}
		return strayComment, t
	}
	if st.block && blockTail().MatchString(t) {
		return strayComment, t
	}
	for _, m := range st.line {
		if strings.HasPrefix(t, m) {
			return lineComment, t
		}
	}
	if j := st.trailing(t); j > 0 {
		return strayComment, t[j:]
	}
	return noComment, ""
}

// trailing is the index of a comment marker after code, outside quotes and after whitespace; 0 means none.
func (st commentStyle) trailing(t string) int {
	markers := st.line
	if st.block {
		markers = append(slices.Clone(markers), "/*")
	}
	var quote byte
	for j := 0; j < len(t); j++ {
		c := t[j]
		if quote != 0 {
			if c == '\\' && quote != '`' {
				j++
			} else if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' || c == '`' {
			quote = c
			continue
		}
		if j > 0 && (t[j-1] == ' ' || t[j-1] == '\t') && hasAnyPrefix(t[j:], markers) {
			return j
		}
	}
	return 0
}

func (st commentStyle) commentAt(cur []string, i int) bool {
	if i < 0 {
		return false
	}
	kind, text := st.comment(strings.TrimSpace(cur[i]))
	return kind != noComment && !directive().MatchString(text)
}

func (st commentStyle) declAt(cur []string, i int) bool {
	if i >= len(cur) || controlWord().MatchString(cur[i]) {
		return false
	}
	return slices.ContainsFunc(st.decl, func(re textx.Pattern) bool { return re().MatchString(cur[i]) })
}

// pyDocstring checks whether line i opens a valid 1-line module doc or structured def/class docstring.
func pyDocstring(cur []string, i int) (doc, ok bool) {
	t := strings.TrimSpace(cur[i])
	m := pyDocOpen().FindStringSubmatch(t)
	if m == nil {
		return false, false
	}
	prev := prevCode(cur, i)
	if prev != "" && !strings.HasSuffix(prev, ":") {
		return false, false
	}
	body := t[len(m[0]):]
	oneLine := len(body) >= 3 && strings.HasSuffix(body, m[1]) && !strings.Contains(body[:len(body)-3], m[1])
	if oneLine {
		return true, !pyControl().MatchString(prev) && utf8.RuneCountInString(t) <= maxCommentRunes
	}
	if prev == "" || pyControl().MatchString(prev) {
		return true, false
	}
	return true, validPyStructuredDoc(cur, i, len(m[0]), m[1])
}

func validPyStructuredDoc(cur []string, start, openLen int, quote string) bool {
	end := findPyDocClose(cur, start, quote)
	if end <= start {
		return false
	}
	firstLine := strings.TrimSpace(cur[start])
	if utf8.RuneCountInString(firstLine) > maxCommentRunes {
		return false
	}
	summary := strings.TrimSpace(firstLine[openLen:])
	idx := start + 1
	if summary == "" {
		if idx >= end {
			return false
		}
		summary = strings.TrimSpace(cur[idx])
		if summary == "" || isPyDocSection(summary) || utf8.RuneCountInString(summary) > maxCommentRunes {
			return false
		}
		idx++
	}
	return validPyDocBody(cur, idx, end, quote)
}

func findPyDocClose(cur []string, start int, quote string) int {
	for k := start + 1; k < len(cur); k++ {
		if strings.Contains(cur[k], quote) {
			return k
		}
	}
	return -1
}

func validPyDocBody(cur []string, from, end int, quote string) bool {
	sectionIndent, inSection, sawSection := -1, false, false
	for k := from; k <= end; k++ {
		raw := cur[k]
		trimmed := strings.TrimSpace(raw)
		if utf8.RuneCountInString(trimmed) > maxCommentRunes {
			return false
		}
		if k == end {
			trimmed = strings.TrimSpace(strings.TrimSuffix(trimmed, quote))
		}
		if trimmed == "" {
			continue
		}
		if isPyDocSection(trimmed) {
			sectionIndent = len(raw) - len(strings.TrimLeft(raw, " \t"))
			inSection, sawSection = true, true
			continue
		}
		indent := len(raw) - len(strings.TrimLeft(raw, " \t"))
		if !inSection || indent <= sectionIndent {
			return false
		}
	}
	return sawSection
}

func isPyDocSection(trimmed string) bool {
	switch trimmed {
	case "Args:", "Returns:", "Raises:", "Yields:", "Attributes:":
		return true
	default:
		return false
	}
}

func prevCode(cur []string, i int) string {
	for j := i - 1; j >= 0; j-- {
		t := strings.TrimSpace(cur[j])
		if t != "" && !strings.HasPrefix(t, "#") {
			return t
		}
	}
	return ""
}

func hasAnyPrefix(s string, prefixes []string) bool {
	return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(s, p) })
}
