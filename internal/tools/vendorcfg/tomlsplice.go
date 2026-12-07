package vendorcfg

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// tomlEntry is one `key = value` line; key is relative to its section and may be dotted.
type tomlEntry struct {
	key      []string
	line     int // offset of the start of the entry's first line
	valStart int
	valEnd   int
	end      int // offset just past the newline that ends the entry
}

// tomlSection is the root (empty path) or one [table] or [[array]] header with the entries under it.
type tomlSection struct {
	path    []string
	array   bool
	line    int // offset of the header line; 0 for the root
	body    int // offset just past the header line
	entries []tomlEntry
}

// contentEnd is the offset after the section's last entry, so trailing comments stay with the next header.
func (s tomlSection) contentEnd() int {
	if len(s.entries) > 0 {
		return s.entries[len(s.entries)-1].end
	}
	return s.body
}

// tomlSplicer edits a TOML document line by line; every edit re-scans the layout.
type tomlSplicer struct {
	src []byte
}

func (t *tomlSplicer) bytes() []byte { return t.src }

// atomic reports a value written inline (key = {...}) or reached through an array of tables.
func (t *tomlSplicer) atomic(path []string) bool {
	secs, err := parseTOMLLayout(t.src)
	if err != nil {
		return true
	}
	if _, _, ok := findTOMLEntry(secs, path); ok {
		return true
	}
	return touchesArrayTable(secs, path)
}

// set replaces an existing value in place or inserts a key line or a new table.
func (t *tomlSplicer) set(path []string, v any) error {
	secs, err := parseTOMLLayout(t.src)
	if err != nil {
		return err
	}
	if touchesArrayTable(secs, path) {
		return fmt.Errorf("vendorcfg: %s is inside an array of tables", strings.Join(path, "."))
	}
	if si, ei, ok := findTOMLEntry(secs, path); ok {
		text, err := tomlInline(v)
		if err != nil {
			return err
		}
		e := secs[si].entries[ei]
		t.src = replace(t.src, e.valStart, e.valEnd, text)
		return nil
	}
	if m, ok := v.(map[string]any); ok {
		return t.insertTable(secs, path, m)
	}
	if si, at, key, ok := dottedHome(secs, path); ok {
		return t.insertEntry(secs[si], at, key, v)
	}
	parent := path[:len(path)-1]
	if si := findTOMLSection(secs, parent); si >= 0 {
		return t.insertEntry(secs[si], secs[si].contentEnd(), path[len(path)-1:], v)
	}
	return t.insertTable(secs, parent, map[string]any{path[len(path)-1]: v})
}

// insertEntry writes `key = value` at offset at, indented like the section's last entry.
func (t *tomlSplicer) insertEntry(sec tomlSection, at int, key []string, v any) error {
	text, err := tomlInline(v)
	if err != nil {
		return err
	}
	indent := ""
	if len(sec.entries) > 0 {
		indent = lineIndent(t.src, sec.entries[len(sec.entries)-1].line)
	}
	line := indent + tomlKey(key) + " = " + text + "\n"
	if at > 0 && t.src[at-1] != '\n' {
		line = "\n" + line
	}
	if at < len(t.src) && t.src[at] == '[' {
		line += "\n"
	}
	t.src = replace(t.src, at, at, line)
	return nil
}

// insertTable writes [path] with m's keys after the parent table's block, or at the end of the document.
func (t *tomlSplicer) insertTable(secs []tomlSection, path []string, m map[string]any) error {
	if len(path) == 0 {
		return errors.New("vendorcfg: cannot insert a table at the TOML root")
	}
	block, err := tomlTableBlock(path, m)
	if err != nil {
		return err
	}
	at := tableAnchor(secs, path[:len(path)-1], len(t.src))
	before := string(t.src[:at])
	switch {
	case before == "" || strings.HasSuffix(before, "\n\n"):
	case strings.HasSuffix(before, "\n"):
		block = "\n" + block
	default:
		block = "\n\n" + block
	}
	if at < len(t.src) && t.src[at] != '\n' {
		block += "\n"
	}
	t.src = replace(t.src, at, at, block)
	return nil
}

// tableAnchor is the offset after the last table under parent, so a new sub-table joins its family; else eof.
func tableAnchor(secs []tomlSection, parent []string, eof int) int {
	if len(parent) == 0 {
		return eof
	}
	at := -1
	for _, s := range secs {
		if len(s.path) >= len(parent) && slices.Equal(s.path[:len(parent)], parent) {
			at = max(at, s.contentEnd())
		}
	}
	if at < 0 {
		return eof
	}
	return at
}

// del removes the key line, or every table under path together with dotted keys that reach into it.
func (t *tomlSplicer) del(path []string) error {
	secs, err := parseTOMLLayout(t.src)
	if err != nil {
		return err
	}
	if si, ei, ok := findTOMLEntry(secs, path); ok {
		e := secs[si].entries[ei]
		t.src = replace(t.src, e.line, e.end, "")
		return nil
	}
	var cuts [][2]int
	for _, s := range secs {
		if len(s.path) >= len(path) && slices.Equal(s.path[:len(path)], path) {
			cuts = append(cuts, [2]int{headComments(t.src, s.line), skipBlankLines(t.src, s.contentEnd())})
			continue
		}
		for _, e := range s.entries {
			full := append(slices.Clip(s.path), e.key...)
			if len(full) > len(path) && slices.Equal(full[:len(path)], path) {
				cuts = append(cuts, [2]int{e.line, e.end})
			}
		}
	}
	slices.SortFunc(cuts, func(a, b [2]int) int { return b[0] - a[0] })
	for _, c := range cuts {
		t.src = replace(t.src, c[0], c[1], "")
	}
	return nil
}

// headComments returns the start of the comment lines directly above the header at line, which describe it.
func headComments(src []byte, line int) int {
	for line > 0 {
		prev := lineStart(src, line-1)
		if !bytes.HasPrefix(bytes.TrimLeft(src[prev:line], " \t"), []byte("#")) {
			return line
		}
		line = prev
	}
	return line
}

// skipBlankLines returns the offset after any whitespace-only lines starting at pos.
func skipBlankLines(src []byte, pos int) int {
	for pos < len(src) {
		nl := bytes.IndexByte(src[pos:], '\n')
		if nl < 0 || len(bytes.TrimSpace(src[pos:pos+nl])) > 0 {
			return pos
		}
		pos += nl + 1
	}
	return pos
}

// findTOMLEntry finds the entry whose section path plus key equals path, outside arrays of tables.
func findTOMLEntry(secs []tomlSection, path []string) (int, int, bool) {
	for si, s := range secs {
		if s.array || len(s.path) >= len(path) || !slices.Equal(s.path, path[:len(s.path)]) {
			continue
		}
		rest := path[len(s.path):]
		for ei, e := range s.entries {
			if slices.Equal(e.key, rest) {
				return si, ei, true
			}
		}
	}
	return 0, 0, false
}

// findTOMLSection returns the index of the plain table with exactly this path, or -1; the root has an empty path.
func findTOMLSection(secs []tomlSection, path []string) int {
	for si, s := range secs {
		if !s.array && slices.Equal(s.path, path) {
			return si
		}
	}
	return -1
}

// dottedHome finds a section spelling path's parent with dotted keys: index, offset after them, key to write.
func dottedHome(secs []tomlSection, path []string) (int, int, []string, bool) {
	parent := path[:len(path)-1]
	for si, s := range secs {
		if s.array || len(s.path) >= len(parent) || !slices.Equal(s.path, parent[:len(s.path)]) {
			continue
		}
		prefix := parent[len(s.path):]
		at := -1
		for _, e := range s.entries {
			if len(e.key) > len(prefix) && slices.Equal(e.key[:len(prefix)], prefix) {
				at = e.end
			}
		}
		if at >= 0 {
			return si, at, path[len(s.path):], true
		}
	}
	return 0, 0, nil, false
}

// touchesArrayTable reports whether path names, contains or sits inside a [[array]] table.
func touchesArrayTable(secs []tomlSection, path []string) bool {
	for _, s := range secs {
		if !s.array {
			continue
		}
		n := min(len(s.path), len(path))
		if slices.Equal(s.path[:n], path[:n]) {
			return true
		}
	}
	return false
}

// parseTOMLLayout scans the document into sections and entries without decoding values.
func parseTOMLLayout(src []byte) ([]tomlSection, error) {
	secs := []tomlSection{{}}
	for i := 0; i < len(src); {
		j := skipTOMLBlank(src, i)
		switch {
		case j >= len(src):
			return secs, nil
		case src[j] == '\n' || src[j] == '\r' || src[j] == '#':
			i = nextLine(src, j)
		case src[j] == '[':
			sec, err := parseTOMLHeader(src, i, j)
			if err != nil {
				return nil, err
			}
			secs = append(secs, sec)
			i = sec.body
		default:
			e, err := parseTOMLEntry(src, i, j)
			if err != nil {
				return nil, err
			}
			secs[len(secs)-1].entries = append(secs[len(secs)-1].entries, e)
			i = e.end
		}
	}
	return secs, nil
}

// parseTOMLHeader reads `[a.b]` or `[[a.b]]` whose bracket is at j on the line starting at line.
func parseTOMLHeader(src []byte, line, j int) (tomlSection, error) {
	sec := tomlSection{line: line, array: j+1 < len(src) && src[j+1] == '['}
	k := j + 1
	if sec.array {
		k++
	}
	path, k, err := parseTOMLKey(src, k)
	if err != nil {
		return tomlSection{}, err
	}
	closing := "]"
	if sec.array {
		closing = "]]"
	}
	if !bytes.HasPrefix(src[k:], []byte(closing)) {
		return tomlSection{}, fmt.Errorf("vendorcfg: TOML header at offset %d is not closed", j)
	}
	end, err := restOfLine(src, k+len(closing))
	if err != nil {
		return tomlSection{}, err
	}
	sec.path, sec.body = path, end
	return sec, nil
}

// parseTOMLEntry reads `key = value` whose key starts at j on the line starting at line.
func parseTOMLEntry(src []byte, line, j int) (tomlEntry, error) {
	key, k, err := parseTOMLKey(src, j)
	if err != nil {
		return tomlEntry{}, err
	}
	if k >= len(src) || src[k] != '=' {
		return tomlEntry{}, fmt.Errorf("vendorcfg: expected '=' after TOML key at offset %d", j)
	}
	vs := skipTOMLBlank(src, k+1)
	ve, err := tomlValueEnd(src, vs)
	if err != nil {
		return tomlEntry{}, err
	}
	end, err := restOfLine(src, ve)
	if err != nil {
		return tomlEntry{}, err
	}
	return tomlEntry{key: key, line: line, valStart: vs, valEnd: ve, end: end}, nil
}

// parseTOMLKey reads a bare, quoted or dotted key at k and returns its parts and the offset after trailing blanks.
func parseTOMLKey(src []byte, k int) ([]string, int, error) {
	var parts []string
	for {
		k = skipTOMLBlank(src, k)
		part, next, err := parseTOMLKeyPart(src, k)
		if err != nil {
			return nil, 0, err
		}
		parts = append(parts, part)
		k = skipTOMLBlank(src, next)
		if k >= len(src) || src[k] != '.' {
			return parts, k, nil
		}
		k++
	}
}

// parseTOMLKeyPart reads one key segment: "basic", 'literal' or bare.
func parseTOMLKeyPart(src []byte, k int) (string, int, error) {
	if k >= len(src) {
		return "", 0, errors.New("vendorcfg: TOML key expected at end of input")
	}
	switch src[k] {
	case '"':
		end := jsonStringEnd(src, k)
		s, err := strconv.Unquote(string(src[k:end]))
		if err != nil {
			return "", 0, fmt.Errorf("vendorcfg: bad TOML key at offset %d: %w", k, err)
		}
		return s, end, nil
	case '\'':
		end := bytes.IndexByte(src[k+1:], '\'')
		if end < 0 {
			return "", 0, fmt.Errorf("vendorcfg: unterminated TOML key at offset %d", k)
		}
		return string(src[k+1 : k+1+end]), k + end + 2, nil
	}
	end := k
	for end < len(src) && isBareKeyByte(src[end]) {
		end++
	}
	if end == k {
		return "", 0, fmt.Errorf("vendorcfg: TOML key expected at offset %d", k)
	}
	return string(src[k:end]), end, nil
}

// tomlValueEnd returns the offset just past the value at k, which may span lines inside brackets or strings.
func tomlValueEnd(src []byte, k int) (int, error) {
	depth, last := 0, k
	for k < len(src) {
		c := src[k]
		switch c {
		case '"', '\'':
			end, err := tomlStringEnd(src, k)
			if err != nil {
				return 0, err
			}
			k, last = end, end
		case '#', '\n':
			if depth == 0 {
				return last, nil
			}
			k = nextLine(src, k)
		case ' ', '\t', '\r':
			k++
		default:
			depth += bracketStep(c)
			k++
			last = k
		}
	}
	return last, nil
}

// bracketStep is +1 for an opening bracket or brace, -1 for a closing one, else 0.
func bracketStep(c byte) int {
	switch c {
	case '[', '{':
		return 1
	case ']', '}':
		return -1
	}
	return 0
}

// tomlStringEnd returns the offset just past the basic, literal or multi-line string at k.
func tomlStringEnd(src []byte, k int) (int, error) {
	q := src[k]
	if bytes.HasPrefix(src[k:], []byte{q, q, q}) {
		return tomlTripleEnd(src, k)
	}
	if q == '"' {
		return jsonStringEnd(src, k), nil
	}
	end := bytes.IndexByte(src[k+1:], '\'')
	if end < 0 {
		return 0, fmt.Errorf("vendorcfg: unterminated TOML string at offset %d", k)
	}
	return k + end + 2, nil
}

// tomlTripleEnd returns the offset just past the multi-line string at k; up to two extra quotes belong to it.
func tomlTripleEnd(src []byte, k int) (int, error) {
	q := src[k]
	for j := k + 3; j+2 < len(src); j++ {
		if q == '"' && src[j] == '\\' {
			j++
			continue
		}
		if src[j] != q || src[j+1] != q || src[j+2] != q {
			continue
		}
		end := j + 3
		for n := 0; n < 2 && end < len(src) && src[end] == q; n++ {
			end++
		}
		return end, nil
	}
	return 0, fmt.Errorf("vendorcfg: unterminated TOML multi-line string at offset %d", k)
}

// restOfLine accepts blanks and a comment after a value or header and returns the offset of the next line.
func restOfLine(src []byte, k int) (int, error) {
	k = skipTOMLBlank(src, k)
	if k < len(src) && src[k] == '#' {
		return nextLine(src, k), nil
	}
	if k < len(src) && src[k] == '\r' {
		k++
	}
	if k >= len(src) {
		return len(src), nil
	}
	if src[k] != '\n' {
		return 0, fmt.Errorf("vendorcfg: unexpected TOML text at offset %d", k)
	}
	return k + 1, nil
}

// nextLine returns the offset after the newline at or after k, or len(src).
func nextLine(src []byte, k int) int {
	if nl := bytes.IndexByte(src[k:], '\n'); nl >= 0 {
		return k + nl + 1
	}
	return len(src)
}

// skipTOMLBlank skips spaces and tabs.
func skipTOMLBlank(src []byte, k int) int {
	for k < len(src) && (src[k] == ' ' || src[k] == '\t') {
		k++
	}
	return k
}

// isBareKeyByte reports a byte allowed in a bare TOML key.
func isBareKeyByte(c byte) bool {
	return c == '_' || c == '-' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// tomlKey spells a dotted key, quoting parts that are not bare.
func tomlKey(parts []string) string {
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = p
		if p == "" || strings.IndexFunc(p, func(r rune) bool { return r > 127 || !isBareKeyByte(byte(r)) }) >= 0 {
			out[i] = tomlQuote(p)
		}
	}
	return strings.Join(out, ".")
}

// tomlTableBlock renders [path] with m's scalar keys first and nested tables after, keys sorted.
func tomlTableBlock(path []string, m map[string]any) (string, error) {
	scalars, subs, err := tomlTableBody(m)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if scalars != "" || len(subs) == 0 {
		b.WriteString("[")
		b.WriteString(tomlKey(path))
		b.WriteString("]\n")
		b.WriteString(scalars)
	}
	for _, k := range subs {
		sub, err := tomlTableBlock(child(path, k), m[k].(map[string]any))
		if err != nil {
			return "", err
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(sub)
	}
	return b.String(), nil
}

// tomlTableBody renders m's non-table keys as lines and returns the keys of its sub-tables, both sorted.
func tomlTableBody(m map[string]any) (string, []string, error) {
	var b strings.Builder
	var subs []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if _, ok := m[k].(map[string]any); ok {
			subs = append(subs, k)
			continue
		}
		text, err := tomlInline(m[k])
		if err != nil {
			return "", nil, err
		}
		b.WriteString(tomlKey([]string{k}))
		b.WriteString(" = ")
		b.WriteString(text)
		b.WriteString("\n")
	}
	return b.String(), subs, nil
}

// marshalTOML writes a whole document: root keys first, then one block per table, like a spliced file.
func marshalTOML(tree map[string]any) ([]byte, error) {
	scalars, subs, err := tomlTableBody(tree)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString(scalars)
	for _, k := range subs {
		block, err := tomlTableBlock([]string{k}, tree[k].(map[string]any))
		if err != nil {
			return nil, err
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(block)
	}
	return []byte(b.String()), nil
}

// tomlInline renders a value on one line: strings, numbers, booleans, datetimes, arrays and inline tables.
func tomlInline(v any) (string, error) {
	if text, ok := tomlScalar(v); ok {
		return text, nil
	}
	switch t := v.(type) {
	case []string:
		return tomlArray(len(t), func(i int) any { return t[i] })
	case []any:
		return tomlArray(len(t), func(i int) any { return t[i] })
	case []map[string]any:
		return tomlArray(len(t), func(i int) any { return t[i] })
	case map[string]any:
		return tomlInlineTable(t)
	}
	return "", fmt.Errorf("vendorcfg: cannot write %T as a TOML value", v)
}

// tomlScalar renders a string, number, boolean or datetime; ok is false for containers and unknown types.
func tomlScalar(v any) (string, bool) {
	switch t := v.(type) {
	case string:
		return tomlQuote(t), true
	case bool:
		return strconv.FormatBool(t), true
	case int:
		return strconv.Itoa(t), true
	case int64:
		return strconv.FormatInt(t, 10), true
	case float64:
		return tomlFloat(t), true
	case json.Number:
		return t.String(), true
	case time.Time:
		return t.Format(time.RFC3339Nano), true
	case fmt.Stringer:
		return t.String(), true
	}
	return "", false
}

// tomlArray renders n items as [a, b].
func tomlArray(n int, item func(int) any) (string, error) {
	parts := make([]string, n)
	for i := range n {
		text, err := tomlInline(item(i))
		if err != nil {
			return "", err
		}
		parts[i] = text
	}
	return "[" + strings.Join(parts, ", ") + "]", nil
}

// tomlInlineTable renders { k = v, ... } with sorted keys.
func tomlInlineTable(m map[string]any) (string, error) {
	if len(m) == 0 {
		return "{}", nil
	}
	parts := make([]string, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		text, err := tomlInline(m[k])
		if err != nil {
			return "", err
		}
		parts = append(parts, tomlKey([]string{k})+" = "+text)
	}
	return "{ " + strings.Join(parts, ", ") + " }", nil
}

// tomlFloat renders a float so it reads back as a float, never an integer.
func tomlFloat(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	s := strconv.FormatFloat(f, 'g', -1, 64)
	if !strings.ContainsAny(s, ".e") {
		s += ".0"
	}
	return s
}

// tomlQuote writes a TOML basic string, escaping quotes, backslashes and control characters.
func tomlQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
