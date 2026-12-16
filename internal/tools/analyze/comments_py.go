package analyze

import (
	"strings"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/platform/textx"
)

var (
	pyDeclHeaderRe = textx.LazyRegexp(`^\s*((async\s+)?def|class)\s+([A-Za-z_]\w*)`)
	pyControlRe    = textx.LazyRegexp(`^(if|elif|else|for|while|try|except|finally|with|match|case|async\s+(for|with))\b`)
	pyDocQuoteRe   = textx.LazyRegexp(`^[rRuUbBfF]{0,2}("""|''')`)
)

func scanPythonComments(rel string, src []byte) []CommentSpan {
	lines := strings.Split(string(src), "\n")
	var out []CommentSpan
	curSym := "file:" + rel
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		if m := pyDeclHeaderRe().FindStringSubmatch(line); m != nil {
			curSym = "sym:" + rel + "." + m[3]
		}
		if m := pyDocQuoteRe().FindStringSubmatch(t); m != nil {
			sp, nextIdx, ok := parsePyDocstringSpan(rel, curSym, lines, i, m[0], m[1])
			if ok {
				out = append(out, sp)
				i = nextIdx
				continue
			}
		}
		if sp, ok := parsePyHashComment(rel, curSym, lines, i); ok {
			out = append(out, sp)
		}
	}
	return out
}

func parsePyDocstringSpan(rel, sym string, lines []string, i int, openTok, quote string) (CommentSpan, int, bool) {
	t := strings.TrimSpace(lines[i])
	prev := prevPyCodeLine(lines, i)
	if prev != "" && !strings.HasSuffix(prev, ":") {
		return CommentSpan{}, i, false
	}
	body := t[len(openTok):]
	oneLine := len(body) >= 3 && strings.HasSuffix(body, quote) && !strings.Contains(body[:len(body)-3], quote)
	if oneLine {
		sp := CommentSpan{File: rel, StartLine: i + 1, EndLine: i + 1, Lang: "python", Symbol: sym, Text: compactSpanText(t)}
		if prev == "" {
			sp.Placement = PlacementFileHeader
		} else {
			sp.Placement = PlacementDeclDoc
		}
		if pyControlRe().MatchString(prev) {
			sp.Placement, sp.Violation = PlacementInline, ViolationStray
		} else if utf8.RuneCountInString(t) > maxDocCommentRunes {
			sp.Violation = ViolationOver120
		}
		return sp, i, true
	}
	end := findPyCloseLine(lines, i, quote)
	if end < 0 {
		return CommentSpan{}, i, false
	}
	sp := CommentSpan{
		File: rel, StartLine: i + 1, EndLine: end + 1, Lang: "python", Symbol: sym,
		Placement: PlacementDeclDoc, Text: compactSpanText(strings.Join(lines[i:end+1], " ")),
	}
	if prev == "" || pyControlRe().MatchString(prev) {
		sp.Placement, sp.Violation = PlacementMultiline, ViolationMultiline
		return sp, end, true
	}
	if v := validatePyStructuredDoc(lines, i, end, len(openTok), quote); v != ViolationNone {
		sp.Violation = v
	}
	return sp, end, true
}

func validatePyStructuredDoc(lines []string, start, end, openLen int, quote string) CommentViolationKind {
	first := strings.TrimSpace(lines[start])
	if utf8.RuneCountInString(first) > maxDocCommentRunes {
		return ViolationOver120
	}
	summary := strings.TrimSpace(first[openLen:])
	idx := start + 1
	if summary == "" {
		if idx >= end {
			return ViolationPyDoc
		}
		summary = strings.TrimSpace(lines[idx])
		if summary == "" || isPySectionTitle(summary) {
			return ViolationPyDoc
		}
		if utf8.RuneCountInString(summary) > maxDocCommentRunes {
			return ViolationOver120
		}
		idx++
	}
	sectionIndent, inSection, sawSection := -1, false, false
	for k := idx; k <= end; k++ {
		raw := lines[k]
		trimmed := strings.TrimSpace(raw)
		if utf8.RuneCountInString(trimmed) > maxDocCommentRunes {
			return ViolationOver120
		}
		if k == end {
			trimmed = strings.TrimSpace(strings.TrimSuffix(trimmed, quote))
		}
		if trimmed == "" {
			continue
		}
		if isPySectionTitle(trimmed) {
			sectionIndent = len(raw) - len(strings.TrimLeft(raw, " \t"))
			inSection, sawSection = true, true
			continue
		}
		indent := len(raw) - len(strings.TrimLeft(raw, " \t"))
		if !inSection || indent <= sectionIndent {
			return ViolationPyDoc
		}
	}
	if !sawSection {
		return ViolationPyDoc
	}
	return ViolationNone
}

func parsePyHashComment(rel, sym string, lines []string, i int) (CommentSpan, bool) {
	t := strings.TrimSpace(lines[i])
	if strings.HasPrefix(t, "#") {
		if commentDirectiveRe().MatchString(t) {
			return CommentSpan{File: rel, StartLine: i + 1, EndLine: i + 1, Lang: "python", Symbol: sym, Placement: PlacementDirective, Text: compactSpanText(t)}, true
		}
		prevHash := i > 0 && strings.HasPrefix(strings.TrimSpace(lines[i-1]), "#") && !commentDirectiveRe().MatchString(strings.TrimSpace(lines[i-1]))
		nextDecl := i+1 < len(lines) && pyDeclHeaderRe().MatchString(lines[i+1])
		sp := CommentSpan{File: rel, StartLine: i + 1, EndLine: i + 1, Lang: "python", Symbol: sym, Text: compactSpanText(t)}
		switch {
		case prevHash:
			sp.Placement, sp.Violation = PlacementMultiline, ViolationMultiline
		case nextDecl:
			sp.Placement = PlacementDeclDoc
			if utf8.RuneCountInString(t) > maxDocCommentRunes {
				sp.Violation = ViolationOver120
			}
		default:
			sp.Placement, sp.Violation = PlacementInline, ViolationStray
		}
		return sp, true
	}
	if idx := trailingMarkerIdx(t, "#"); idx > 0 {
		tail := strings.TrimSpace(t[idx:])
		if !commentDirectiveRe().MatchString(tail) {
			return CommentSpan{File: rel, StartLine: i + 1, EndLine: i + 1, Lang: "python", Symbol: sym, Placement: PlacementTrailing, Violation: ViolationStray, Text: compactSpanText(tail)}, true
		}
	}
	return CommentSpan{}, false
}

func prevPyCodeLine(lines []string, i int) string {
	for j := i - 1; j >= 0; j-- {
		t := strings.TrimSpace(lines[j])
		if t != "" && !strings.HasPrefix(t, "#") {
			return t
		}
	}
	return ""
}

func findPyCloseLine(lines []string, start int, quote string) int {
	for k := start + 1; k < len(lines); k++ {
		if strings.Contains(lines[k], quote) {
			return k
		}
	}
	return -1
}

func isPySectionTitle(trimmed string) bool {
	switch trimmed {
	case "Args:", "Returns:", "Raises:", "Yields:", "Attributes:":
		return true
	default:
		return false
	}
}
