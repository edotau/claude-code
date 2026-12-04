package skilldoc

import (
	"fmt"
	"strconv"
	"strings"
)

// Op is a comparison operator.
type Op string

// Comparison operators.
const (
	OpEq Op = "=="
	OpNe Op = "!="
	OpLt Op = "<"
	OpLe Op = "<="
	OpGt Op = ">"
	OpGe Op = ">="
)

// Compare is one `ref op literal` term; Lit is int64, string or bool.
type Compare struct {
	Ref []string
	Op  Op
	Lit any
}

// When is `ref op literal { && ref op literal }` (no CEL, ||, !, parentheses or arithmetic); every term must hold.
type When struct {
	Source string
	Terms  []Compare
}

// Scope is a read-only view of inputs and earlier step outputs; absent means skipped or not run.
type Scope interface {
	Lookup(ref []string) (any, bool)
}

// MapScope walks nested maps: {"scope": {"count": 20}} answers ref [scope count].
type MapScope map[string]any

// Lookup walks the map by ref.
func (m MapScope) Lookup(ref []string) (any, bool) {
	var cur any = map[string]any(m)
	for _, part := range ref {
		next, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = next[part]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// ParseWhen parses src; the error names the byte offset of the first problem.
func ParseWhen(src string) (When, error) {
	p := &whenParser{src: src}
	w := When{Source: src}
	for {
		c, err := p.compare()
		if err != nil {
			return When{}, err
		}
		w.Terms = append(w.Terms, c)
		if p.skip(); p.pos >= len(src) {
			return w, nil
		}
		if !strings.HasPrefix(src[p.pos:], "&&") {
			return When{}, p.errf("expected && or end")
		}
		p.pos += 2
	}
}

type whenParser struct {
	src string
	pos int
}

func (p *whenParser) errf(format string, a ...any) error {
	return fmt.Errorf("when %q at %d: %s", p.src, p.pos, fmt.Sprintf(format, a...))
}

func (p *whenParser) skip() {
	for p.pos < len(p.src) && (p.src[p.pos] == ' ' || p.src[p.pos] == '\t') {
		p.pos++
	}
}

func isIdentStart(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

func isIdentByte(c byte) bool { return isIdentStart(c) || c >= '0' && c <= '9' || c == '_' || c == '-' }

// ident reads one identifier.
func (p *whenParser) ident() (string, error) {
	start := p.pos
	if p.pos >= len(p.src) || !isIdentStart(p.src[p.pos]) {
		return "", p.errf("expected identifier")
	}
	for p.pos < len(p.src) && isIdentByte(p.src[p.pos]) {
		p.pos++
	}
	return p.src[start:p.pos], nil
}

func (p *whenParser) compare() (Compare, error) {
	var c Compare
	p.skip()
	for {
		id, err := p.ident()
		if err != nil {
			return c, err
		}
		c.Ref = append(c.Ref, id)
		if p.pos < len(p.src) && p.src[p.pos] == '.' {
			p.pos++
			continue
		}
		break
	}
	p.skip()
	op, err := p.op()
	if err != nil {
		return c, err
	}
	c.Op = op
	p.skip()
	c.Lit, err = p.literal()
	return c, err
}

func (p *whenParser) op() (Op, error) {
	for _, o := range []Op{OpEq, OpNe, OpLe, OpGe, OpLt, OpGt} {
		if strings.HasPrefix(p.src[p.pos:], string(o)) {
			p.pos += len(o)
			return o, nil
		}
	}
	return "", p.errf("expected comparison operator")
}

func (p *whenParser) literal() (any, error) {
	rest := p.src[p.pos:]
	switch {
	case rest == "":
		return nil, p.errf("expected literal")
	case rest[0] == '"':
		return p.str(rest)
	case rest[0] >= '0' && rest[0] <= '9':
		return p.integer(rest)
	}
	for _, w := range []string{"true", "false"} {
		if strings.HasPrefix(rest, w) {
			p.pos += len(w)
			return w == "true", nil
		}
	}
	return nil, p.errf("expected integer, string, true or false")
}

func (p *whenParser) str(rest string) (any, error) {
	end := strings.IndexAny(rest[1:], "\"\n")
	if end < 0 || rest[1+end] != '"' {
		return nil, p.errf("unterminated string")
	}
	p.pos += end + 2
	return rest[1 : 1+end], nil
}

func (p *whenParser) integer(rest string) (any, error) {
	n := 0
	for n < len(rest) && rest[n] >= '0' && rest[n] <= '9' {
		n++
	}
	v, err := strconv.ParseInt(rest[:n], 10, 64)
	if err != nil {
		return nil, p.errf("bad integer: %v", err)
	}
	p.pos += n
	return v, nil
}

// Eval reports whether every term holds; an absent ref is false, a type mismatch an error.
func (w When) Eval(sc Scope) (bool, error) {
	for _, t := range w.Terms {
		got, found := sc.Lookup(t.Ref)
		if !found {
			return false, nil
		}
		ok, err := t.holds(normalize(got))
		if err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

// normalize folds the integer and float kinds a decoder may produce into int64.
func normalize(v any) any {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int32:
		return int64(n)
	case uint:
		return int64(n)
	case float64:
		if n == float64(int64(n)) {
			return int64(n)
		}
	}
	return v
}

func (c Compare) holds(got any) (bool, error) {
	name := strings.Join(c.Ref, ".")
	if fmt.Sprintf("%T", got) != fmt.Sprintf("%T", c.Lit) {
		return false, fmt.Errorf("when: %s is %T, compared with %T", name, got, c.Lit)
	}
	switch g := got.(type) {
	case int64:
		return orderedHolds(c.Op, int64Cmp(g, c.Lit.(int64))), nil
	case string:
		if c.Op != OpEq && c.Op != OpNe {
			return false, fmt.Errorf("when: %s %s needs integers", name, c.Op)
		}
		return (g == c.Lit.(string)) == (c.Op == OpEq), nil
	case bool:
		if c.Op != OpEq && c.Op != OpNe {
			return false, fmt.Errorf("when: %s %s needs integers", name, c.Op)
		}
		return (g == c.Lit.(bool)) == (c.Op == OpEq), nil
	}
	return false, fmt.Errorf("when: %s has unsupported type %T", name, got)
}

func int64Cmp(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// orderedHolds applies op to a three-way comparison result.
func orderedHolds(op Op, cmp int) bool {
	switch op {
	case OpEq:
		return cmp == 0
	case OpNe:
		return cmp != 0
	case OpLt:
		return cmp < 0
	case OpLe:
		return cmp <= 0
	case OpGt:
		return cmp > 0
	}
	return cmp >= 0
}
