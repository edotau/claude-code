package shell

import (
	"errors"
	"strings"
)

type TokenKind int

const (
	TokenWord TokenKind = iota
	TokenOperator
	TokenRedirect
	TokenHeredoc
)

func (k TokenKind) String() string {
	switch k {
	case TokenWord:
		return "word"
	case TokenOperator:
		return "operator"
	case TokenRedirect:
		return "redirect"
	case TokenHeredoc:
		return "heredoc"
	default:
		return "unknown"
	}
}

type Token struct {
	Kind  TokenKind
	Raw   string
	Text  string
	Start int
	End   int
}

type Segment struct {
	Tokens      []Token
	Words       []string
	HasPipe     bool
	HasRedirect bool
	HasSubshell bool
	HasHeredoc  bool
	Op          string
}

var (
	errUnterminatedSingle = errors.New("shell: unterminated single quote")
	errUnterminatedDouble = errors.New("shell: unterminated double quote")
	errUnterminatedBack   = errors.New("shell: unterminated backtick substitution")
	errUnterminatedSub    = errors.New("shell: unterminated command substitution")
	errUnterminatedParam  = errors.New("shell: unterminated parameter expansion")
)

// SplitSegments partitions a command string on control and pipeline operators while tracking shell syntax hazards.
func SplitSegments(cmd string) ([]Segment, error) {
	segments := make([]Segment, 0, 4)
	var cur Segment
	target := false // the next word names a redirect file or heredoc delimiter, so it is a token but not a word
	for i := 0; i < len(cmd); {
		i = skipHorizontalSpace(cmd, i)
		if i >= len(cmd) {
			break
		}
		if cmd[i] == '#' {
			i = skipComment(cmd, i)
			continue
		}
		if cmd[i] == '(' || cmd[i] == ')' {
			cur.HasSubshell = true
			i++
			continue
		}
		if tok, ok := scanRedirectOrHeredoc(cmd, i); ok {
			appendNonWordToken(&cur, tok)
			target = takesTarget(tok)
			i = tok.End
			continue
		}
		if op, nextIdx, ok := scanOperator(cmd, i); ok {
			segments, cur = flushSegment(segments, cur, op)
			target = false
			i = nextIdx
			continue
		}
		tok, subshell, err := scanWord(cmd, i)
		if err != nil {
			return nil, err
		}
		cur.addWord(&tok, target)
		target = false
		cur.HasSubshell = cur.HasSubshell || subshell
		i = tok.End
	}
	if len(cur.Tokens) > 0 || cur.HasSubshell {
		segments = append(segments, cur)
	}
	if len(segments) == 0 {
		return nil, nil
	}
	return segments, nil
}

// addWord appends a word token; a redirect target or heredoc delimiter is a token but not one of the words.
func (s *Segment) addWord(tok *Token, target bool) {
	if s.Tokens == nil {
		s.Tokens = make([]Token, 0, 4)
	}
	s.Tokens = append(s.Tokens, *tok)
	if target {
		return
	}
	if s.Words == nil {
		s.Words = make([]string, 0, 4)
	}
	s.Words = append(s.Words, tok.Text)
}

// SplitWords flattens segment words (no redirect targets or heredoc delimiters) with quote and escape validation.
func SplitWords(cmd string) ([]string, error) {
	segments, err := SplitSegments(cmd)
	if len(segments) == 0 {
		return nil, err
	}
	words := segments[0].Words
	for _, seg := range segments[1:] {
		words = append(words, seg.Words...)
	}
	return words, nil
}

// takesTarget reports an operator still waiting for its word (> f, 2>> f, <<-EOF, >& f); 2>&1 and >&- carry theirs.
func takesTarget(tok Token) bool {
	return tok.Kind == TokenHeredoc || strings.ContainsAny(tok.Raw[len(tok.Raw)-1:], "<>|&")
}

func appendNonWordToken(cur *Segment, tok Token) {
	cur.Tokens = append(cur.Tokens, tok)
	if tok.Kind == TokenHeredoc {
		cur.HasHeredoc = true
		return
	}
	cur.HasRedirect = true
}

func flushSegment(segments []Segment, cur Segment, op string) ([]Segment, Segment) {
	isPipe := op == "|" || op == "|&"
	if len(cur.Tokens) == 0 && !cur.HasSubshell && !cur.HasPipe && !isPipe {
		return segments, Segment{}
	}
	cur.Op = op
	if isPipe {
		cur.HasPipe = true
	}
	segments = append(segments, cur)
	return segments, Segment{HasPipe: isPipe}
}

func skipHorizontalSpace(s string, i int) int {
	for i < len(s) {
		if s[i] == ' ' || s[i] == '\t' || s[i] == '\r' {
			i++
			continue
		}
		if s[i] == '\\' && i+1 < len(s) && s[i+1] == '\n' {
			i += 2
			continue
		}
		break
	}
	return i
}

func skipComment(s string, i int) int {
	for i < len(s) && s[i] != '\n' {
		i++
	}
	return i
}

func scanOperator(s string, i int) (string, int, bool) {
	if s[i] == '\n' {
		return "\n", i + 1, true
	}
	if i+1 < len(s) {
		two := s[i : i+2]
		if two == "||" || two == "&&" || two == "|&" {
			return two, i + 2, true
		}
	}
	if s[i] == '|' || s[i] == ';' || s[i] == '&' {
		return s[i : i+1], i + 1, true
	}
	return "", i, false
}

func scanRedirectOrHeredoc(s string, start int) (Token, bool) {
	i := start
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i >= len(s) {
		return Token{}, false
	}
	if i == start && s[i] == '&' {
		if strings.HasPrefix(s[i:], "&>>") {
			return makeToken(TokenRedirect, s, start, i+3), true
		}
		if strings.HasPrefix(s[i:], "&>") {
			return makeToken(TokenRedirect, s, start, i+2), true
		}
		return Token{}, false
	}
	if s[i] != '<' && s[i] != '>' {
		return Token{}, false
	}
	return finishRedirectOrHeredoc(s, start, i), true
}

func finishRedirectOrHeredoc(s string, start, i int) Token {
	rest := s[i:]
	if strings.HasPrefix(rest, "<<<") {
		return makeToken(TokenRedirect, s, start, i+3)
	}
	if strings.HasPrefix(rest, "<<-") {
		return makeToken(TokenHeredoc, s, start, i+3)
	}
	if strings.HasPrefix(rest, "<<") {
		return makeToken(TokenHeredoc, s, start, i+2)
	}
	if strings.HasPrefix(rest, ">&") || strings.HasPrefix(rest, "<&") {
		end := consumeDupTarget(s, i+2)
		return makeToken(TokenRedirect, s, start, end)
	}
	if strings.HasPrefix(rest, ">>") || strings.HasPrefix(rest, ">|") || strings.HasPrefix(rest, "<>") {
		return makeToken(TokenRedirect, s, start, i+2)
	}
	return makeToken(TokenRedirect, s, start, i+1)
}

func consumeDupTarget(s string, i int) int {
	if i < len(s) && s[i] == '-' {
		return i + 1
	}
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return i
}

func makeToken(kind TokenKind, s string, start, end int) Token {
	raw := s[start:end]
	return Token{Kind: kind, Raw: raw, Text: raw, Start: start, End: end}
}

func scanWord(s string, start int) (Token, bool, error) {
	i := start
	for i < len(s) && safeBare[s[i]] {
		i++
	}
	if i == len(s) || isWordBoundary(s, i) {
		return makeToken(TokenWord, s, start, i), false, nil
	}
	if i == start && s[i] == '\'' {
		end := i + 2 + strings.IndexByte(s[i+1:], '\'')
		if end > i+1 && (end == len(s) || isWordBoundary(s, end)) {
			return Token{Kind: TokenWord, Raw: s[i:end], Text: s[i+1 : end-1], Start: i, End: end}, false, nil
		}
	}
	var buf strings.Builder
	buf.WriteString(s[start:i])
	hasSubshell := false
	for i < len(s) && !isWordBoundary(s, i) {
		next, sub, err := scanWordPart(s, i, &buf)
		if err != nil {
			return Token{}, false, err
		}
		hasSubshell = hasSubshell || sub
		i = next
	}
	return Token{
		Kind:  TokenWord,
		Raw:   s[start:i],
		Text:  buf.String(),
		Start: start,
		End:   i,
	}, hasSubshell, nil
}

func isWordBoundary(s string, i int) bool {
	c := s[i]
	switch c {
	case ' ', '\t', '\r', '\n', '|', '&', ';', '<', '>', '(', ')':
		return true
	default:
		return false
	}
}

func scanWordPart(s string, i int, buf *strings.Builder) (int, bool, error) {
	switch s[i] {
	case '\'':
		return scanSingleQuote(s, i, buf)
	case '"':
		return scanDoubleQuote(s, i, buf)
	case '`':
		return scanBacktick(s, i, buf)
	case '\\':
		return scanEscape(s, i, buf), false, nil
	case '$':
		return scanDollar(s, i, buf)
	default:
		buf.WriteByte(s[i])
		return i + 1, false, nil
	}
}

func scanSingleQuote(s string, start int, buf *strings.Builder) (int, bool, error) {
	end := strings.IndexByte(s[start+1:], '\'')
	if end < 0 {
		return 0, false, errUnterminatedSingle
	}
	buf.WriteString(s[start+1 : start+1+end])
	return start + 2 + end, false, nil
}

func scanDoubleQuote(s string, start int, buf *strings.Builder) (int, bool, error) {
	hasSubshell := false
	i := start + 1
	for i < len(s) {
		if s[i] == '"' {
			return i + 1, hasSubshell, nil
		}
		next, sub, err := scanDoubleQuotePart(s, i, buf)
		if err != nil {
			return 0, false, err
		}
		hasSubshell = hasSubshell || sub
		i = next
	}
	return 0, false, errUnterminatedDouble
}

func scanDoubleQuotePart(s string, i int, buf *strings.Builder) (int, bool, error) {
	switch s[i] {
	case '\\':
		return scanDoubleEscape(s, i, buf), false, nil
	case '`':
		return scanBacktick(s, i, buf)
	case '$':
		return scanDollar(s, i, buf)
	default:
		buf.WriteByte(s[i])
		return i + 1, false, nil
	}
}

func scanDoubleEscape(s string, i int, buf *strings.Builder) int {
	if i+1 >= len(s) {
		buf.WriteByte('\\')
		return i + 1
	}
	next := s[i+1]
	if next == '\n' {
		return i + 2
	}
	if next == '"' || next == '\\' || next == '$' || next == '`' {
		buf.WriteByte(next)
		return i + 2
	}
	buf.WriteByte('\\')
	buf.WriteByte(next)
	return i + 2
}

func scanEscape(s string, i int, buf *strings.Builder) int {
	if i+1 >= len(s) {
		buf.WriteByte('\\')
		return i + 1
	}
	if s[i+1] == '\n' {
		return i + 2
	}
	buf.WriteByte(s[i+1])
	return i + 2
}

func scanBacktick(s string, start int, buf *strings.Builder) (int, bool, error) {
	i := start + 1
	for i < len(s) {
		if s[i] == '\\' && i+1 < len(s) {
			i += 2
			continue
		}
		if s[i] == '`' {
			buf.WriteString(s[start : i+1])
			return i + 1, true, nil
		}
		i++
	}
	return 0, false, errUnterminatedBack
}

func scanDollar(s string, start int, buf *strings.Builder) (int, bool, error) {
	if start+1 < len(s) && s[start+1] == '(' {
		end, err := findBalancedClose(s, start+2, '(', ')', errUnterminatedSub)
		if err != nil {
			return 0, false, err
		}
		buf.WriteString(s[start:end])
		return end, true, nil
	}
	if start+1 < len(s) && s[start+1] == '{' {
		end, err := findBalancedClose(s, start+2, '{', '}', errUnterminatedParam)
		if err != nil {
			return 0, false, err
		}
		buf.WriteString(s[start:end])
		return end, false, nil
	}
	buf.WriteByte('$')
	return start + 1, false, nil
}

func findBalancedClose(s string, i int, open, closeByte byte, errUnclosed error) (int, error) {
	depth := 1
	for i < len(s) {
		if s[i] == '\\' && i+1 < len(s) {
			i += 2
			continue
		}
		if s[i] == '\'' || s[i] == '"' || s[i] == '`' {
			next, err := skipQuotedInSub(s, i)
			if err != nil {
				return 0, err
			}
			i = next
			continue
		}
		switch s[i] {
		case open:
			depth++
		case closeByte:
			depth--
			if depth == 0 {
				return i + 1, nil
			}
		}
		i++
	}
	return 0, errUnclosed
}

func skipQuotedInSub(s string, i int) (int, error) {
	var discard strings.Builder
	switch s[i] {
	case '\'':
		next, _, err := scanSingleQuote(s, i, &discard)
		return next, err
	case '"':
		next, _, err := scanDoubleQuote(s, i, &discard)
		return next, err
	default:
		next, _, err := scanBacktick(s, i, &discard)
		return next, err
	}
}
