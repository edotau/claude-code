package lane

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode/utf8"
)

// class orders pattern shapes at equal literal length: an exact path beats a glob, a glob beats a directory.
type class int

const (
	classDir class = iota
	classGlob
	classFile
)

// pattern is one Owns entry split into path segments; deep entries also match every path below them.
type pattern struct {
	raw   string
	segs  []string
	deep  bool
	class class
	lits  int // literal characters, separators included; the first measure of specificity
}

// token is one element of a segment glob; class brackets are kept as any-one-character, a superset.
type token struct {
	star bool
	any  bool
	lit  rune
}

func parsePattern(raw string) (pattern, error) {
	text := strings.TrimPrefix(strings.TrimSpace(raw), "./")
	dir := strings.HasSuffix(text, "/")
	clean := path.Clean(text)
	if text == "" || path.IsAbs(clean) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return pattern{}, fmt.Errorf("owns entry %q is not a repository-relative path", raw)
	}
	p := pattern{raw: raw, segs: strings.Split(clean, "/"), deep: true, class: classFile, lits: strings.Count(clean, "/")}
	glob := false
	for _, seg := range p.segs {
		if _, err := path.Match(seg, ""); err != nil {
			return pattern{}, fmt.Errorf("owns entry %q: %w", raw, err)
		}
		for _, t := range tokenize(seg) {
			if t.star || t.any {
				glob = true
			} else {
				p.lits++
			}
		}
	}
	switch {
	case glob:
		p.class, p.deep = classGlob, dir
	case dir:
		p.class = classDir
	}
	return p, nil
}

// literalPattern owns exactly one path even when its name holds glob characters.
func literalPattern(file string) pattern {
	segs := strings.Split(file, "/")
	return pattern{raw: file, segs: escapeAll(segs), deep: true, class: classFile, lits: utf8.RuneCountInString(file)}
}

func escapeAll(segs []string) []string {
	out := make([]string, len(segs))
	for i, seg := range segs {
		var b strings.Builder
		for _, r := range seg {
			if strings.ContainsRune(`*?[\`, r) {
				b.WriteByte('\\')
			}
			b.WriteRune(r)
		}
		out[i] = b.String()
	}
	return out
}

func tokenize(seg string) []token {
	runes := []rune(seg)
	var tokens []token
	for i := 0; i < len(runes); i++ {
		switch runes[i] {
		case '*':
			tokens = append(tokens, token{star: true})
		case '?':
			tokens = append(tokens, token{any: true})
		case '[':
			for i < len(runes) && runes[i] != ']' {
				i += escapeWidth(runes, i)
			}
			tokens = append(tokens, token{any: true})
		case '\\':
			i++
			if i < len(runes) {
				tokens = append(tokens, token{lit: runes[i]})
			}
		default:
			tokens = append(tokens, token{lit: runes[i]})
		}
	}
	return tokens
}

func escapeWidth(runes []rune, i int) int {
	if runes[i] == '\\' {
		return 2
	}
	return 1
}

// compare orders specificity: more literal characters first, then the shape class.
func (p pattern) compare(q pattern) int {
	if p.lits != q.lits {
		return p.lits - q.lits
	}
	return int(p.class) - int(q.class)
}

func (p pattern) match(file string) bool {
	parts := strings.Split(file, "/")
	if len(parts) < len(p.segs) || (!p.deep && len(parts) != len(p.segs)) {
		return false
	}
	for i, seg := range p.segs {
		if ok, _ := path.Match(seg, parts[i]); !ok {
			return false
		}
	}
	return true
}

// overlaps reports whether some path could match both patterns; bracket classes make it conservative.
func (p pattern) overlaps(q pattern) bool {
	n, m := len(p.segs), len(q.segs)
	if (!p.deep && m > n) || (!q.deep && n > m) || (!p.deep && !q.deep && n != m) {
		return false
	}
	for i := 0; i < min(n, m); i++ {
		if !segmentsMeet(tokenize(p.segs[i]), tokenize(q.segs[i])) {
			return false
		}
	}
	return true
}

// segmentsMeet decides whether two segment globs share a string, by dynamic programming over token positions.
func segmentsMeet(a, b []token) bool {
	meet := make([][]bool, len(a)+1)
	for i := range meet {
		meet[i] = make([]bool, len(b)+1)
	}
	meet[len(a)][len(b)] = true
	for i := len(a); i >= 0; i-- {
		for j := len(b); j >= 0; j-- {
			if i == len(a) && j == len(b) {
				continue
			}
			meet[i][j] = meetStep(a, b, i, j, meet)
		}
	}
	return meet[0][0]
}

func meetStep(a, b []token, i, j int, meet [][]bool) bool {
	switch {
	case i < len(a) && a[i].star:
		return meet[i+1][j] || (j < len(b) && meet[i][j+1])
	case j < len(b) && b[j].star:
		return meet[i][j+1] || (i < len(a) && meet[i+1][j])
	case i == len(a) || j == len(b):
		return false
	case a[i].any || b[j].any || a[i].lit == b[j].lit:
		return meet[i+1][j+1]
	}
	return false
}

// owners is the apply-time ownership table, one slot of patterns per leaf in plan order.
type owners [][]pattern

func newOwners(leaves []CollectLeaf) (owners, error) {
	table := make(owners, len(leaves))
	var errs []error
	for i, leaf := range leaves {
		if leaf.ReadOnly {
			continue
		}
		for _, raw := range leaf.Owns {
			p, err := parsePattern(raw)
			if err != nil {
				errs = append(errs, fmt.Errorf("leaf %d (%s): %w", leaf.Index, leaf.ID, err))
				continue
			}
			table[i] = append(table[i], p)
		}
	}
	return table, errors.Join(errs...)
}

func best(patterns []pattern, file string) (pattern, bool) {
	var top pattern
	found := false
	for _, p := range patterns {
		if p.match(file) && (!found || p.compare(top) > 0) {
			top, found = p, true
		}
	}
	return top, found
}

// owns gives a path to the leaf whose best match is the most specific; a tie, which CheckOwns forbids, owns for both.
func (o owners) owns(slot int, file string) bool {
	mine, ok := best(o[slot], file)
	if !ok {
		return false
	}
	for other, patterns := range o {
		if theirs, found := best(patterns, file); other != slot && found && theirs.compare(mine) > 0 {
			return false
		}
	}
	return true
}

func (o owners) outside(slot int, files []string) []string {
	var out []string
	for _, file := range files {
		if !o.owns(slot, file) {
			out = append(out, file)
		}
	}
	return out
}

// CheckOwns is the plan-time check: two writing leaves whose patterns of equal specificity can share a path.
func CheckOwns(leaves []CollectLeaf) error {
	ordered := byIndex(leaves)
	table, err := newOwners(ordered)
	if err != nil {
		return err
	}
	var errs []error
	for i := range table {
		for j := i + 1; j < len(table); j++ {
			errs = append(errs, clashes(ordered[i], ordered[j], table[i], table[j])...)
		}
	}
	return errors.Join(errs...)
}

func clashes(a, b CollectLeaf, left, right []pattern) []error {
	var errs []error
	for _, p := range left {
		for _, q := range right {
			if p.compare(q) == 0 && p.overlaps(q) {
				errs = append(errs, fmt.Errorf("leaves %d (%s) and %d (%s) both own %q / %q at equal specificity",
					a.Index, a.ID, b.Index, b.ID, p.raw, q.raw))
			}
		}
	}
	return errs
}
