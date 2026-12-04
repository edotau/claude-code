package vendorcfg

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// StripJSONC blanks comments and trailing commas with spaces, keeping newlines, so offsets stay valid in src.
func StripJSONC(src []byte) []byte {
	out := stripComments(src)
	inString := false
	for i := 0; i < len(out); i++ {
		c := out[i]
		switch {
		case inString && c == '\\':
			i++
		case c == '"':
			inString = !inString
		case !inString && c == ',':
			j := skipJSONSpace(out, i+1)
			if j < len(out) && (out[j] == '}' || out[j] == ']') {
				out[i] = ' '
			}
		}
	}
	return out
}

// stripComments blanks // and /* */ comments outside strings, keeping newlines.
func stripComments(src []byte) []byte {
	out := bytes.Clone(src)
	for i := 0; i < len(out); i++ {
		switch {
		case out[i] == '"':
			i = jsonStringEnd(out, i) - 1
		case bytes.HasPrefix(out[i:], []byte("//")):
			i = blankLine(out, i)
		case bytes.HasPrefix(out[i:], []byte("/*")):
			i = blankBlock(out, i)
		}
	}
	return out
}

// blankLine blanks a // comment starting at i and returns the index of its last byte.
func blankLine(out []byte, i int) int {
	for ; i < len(out) && out[i] != '\n'; i++ {
		out[i] = ' '
	}
	return i - 1
}

// blankBlock blanks a /* */ comment starting at i and returns the index of its last byte.
func blankBlock(out []byte, i int) int {
	end := bytes.Index(out[i+2:], []byte("*/"))
	stop := len(out)
	if end >= 0 {
		stop = i + 2 + end + 2
	}
	for j := i; j < stop; j++ {
		if out[j] != '\n' {
			out[j] = ' '
		}
	}
	return stop - 1
}

// jsonStringEnd returns the offset just past the string starting at the quote at i, or len(b) when unterminated.
func jsonStringEnd(b []byte, i int) int {
	for j := i + 1; j < len(b); j++ {
		switch b[j] {
		case '\\':
			j++
		case '"':
			return j + 1
		}
	}
	return len(b)
}

// skipJSONSpace returns the first offset at or after i that is not JSON whitespace.
func skipJSONSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	return i
}

// jsonMember is one key of an object, with offsets into the comment-stripped document.
type jsonMember struct {
	key      string
	keyStart int
	valStart int
	valEnd   int
	comma    int // offset of the comma after the value, or -1
}

// jsonObject is the layout of one object: its braces and members in document order.
type jsonObject struct {
	open, close int
	members     []jsonMember
}

// jsonSplicer edits a JSON or JSONC document by offsets; every edit re-scans, so offsets never go stale.
type jsonSplicer struct {
	src []byte
}

func (j *jsonSplicer) bytes() []byte { return j.src }

// atomic is false: every JSON object can be edited member by member.
func (j *jsonSplicer) atomic([]string) bool { return false }

// set replaces the member's value bytes, or inserts a new member at the end of the parent object.
func (j *jsonSplicer) set(path []string, v any) error {
	plain := stripComments(j.src)
	obj, err := locateObject(plain, path[:len(path)-1])
	if err != nil {
		return err
	}
	unit := indentUnit(plain)
	key := path[len(path)-1]
	if m, ok := obj.member(key); ok {
		valueUnit := unit
		if lineStart(plain, m.keyStart) == lineStart(plain, obj.open) {
			valueUnit = "" // a member on its object's opening line belongs to a one-line object: stay on one line
		}
		text, err := renderJSON(v, lineIndent(j.src, m.keyStart), valueUnit)
		if err != nil {
			return err
		}
		j.src = replace(j.src, m.valStart, m.valEnd, text)
		return nil
	}
	return j.insert(plain, obj, key, v, unit)
}

// insert adds key as the last member, following the object's layout: empty, one-line or one member per line.
func (j *jsonSplicer) insert(plain []byte, obj jsonObject, key string, v any, unit string) error {
	objIndent := lineIndent(j.src, obj.open)
	if len(obj.members) == 0 {
		member, err := renderMember(key, v, objIndent+unit, unit)
		if err != nil {
			return err
		}
		if len(bytes.TrimSpace(j.src[obj.open+1:obj.close])) == 0 {
			j.src = replace(j.src, obj.open+1, obj.close, "\n"+objIndent+unit+member+"\n"+objIndent)
			return nil
		}
		j.src = replace(j.src, obj.close, obj.close, "\n"+objIndent+unit+member+"\n"+objIndent)
		return nil
	}
	first, last := obj.members[0], obj.members[len(obj.members)-1]
	if lineStart(plain, first.keyStart) == lineStart(plain, obj.open) {
		return j.insertInline(last, key, v)
	}
	indent := lineIndent(j.src, first.keyStart)
	member, err := renderMember(key, v, indent, unit)
	if err != nil {
		return err
	}
	at := len(bytes.TrimRight(j.src[:obj.close], " \t\r\n"))
	if last.comma >= 0 {
		j.src = replace(j.src, at, at, "\n"+indent+member+",")
		return nil
	}
	j.src = replace(j.src, at, at, "\n"+indent+member)
	j.src = replace(j.src, last.valEnd, last.valEnd, ",")
	return nil
}

// insertInline appends a member to an object written on one line.
func (j *jsonSplicer) insertInline(last jsonMember, key string, v any) error {
	member, err := renderMember(key, v, "", "")
	if err != nil {
		return err
	}
	if last.comma >= 0 {
		j.src = replace(j.src, last.comma+1, last.comma+1, " "+member+",")
		return nil
	}
	j.src = replace(j.src, last.valEnd, last.valEnd, ", "+member)
	return nil
}

// del removes a member with its separating comma; a missing key is not an error.
func (j *jsonSplicer) del(path []string) error {
	plain := stripComments(j.src)
	obj, err := locateObject(plain, path[:len(path)-1])
	if err != nil {
		return err
	}
	k := obj.index(path[len(path)-1])
	if k < 0 {
		return nil
	}
	if j.delLines(plain, obj, k) {
		return nil
	}
	m := obj.members[k]
	start := obj.open + 1
	if k > 0 {
		start = obj.members[k-1].comma + 1
	}
	switch {
	case m.comma >= 0:
		j.src = replace(j.src, start, m.comma+1, "")
	case k > 0:
		j.src = replace(j.src, obj.members[k-1].comma, m.valEnd, "")
	case len(bytes.TrimSpace(plain[obj.open+1:obj.close])) == len(bytes.TrimSpace(j.src[obj.open+1:obj.close])):
		j.src = replace(j.src, obj.open+1, obj.close, "")
	default:
		j.src = replace(j.src, start, m.valEnd, "")
	}
	return nil
}

// delLines removes a member on lines of its own with its trailing comment; false, changing nothing, otherwise.
func (j *jsonSplicer) delLines(plain []byte, obj jsonObject, k int) bool {
	m := obj.members[k]
	start := lineStart(plain, m.keyStart)
	if len(bytes.TrimSpace(plain[start:m.keyStart])) != 0 {
		return false
	}
	end := m.valEnd
	if m.comma >= 0 {
		end = m.comma + 1
	}
	nl := bytes.IndexByte(plain[end:], '\n')
	if nl < 0 || len(bytes.TrimSpace(plain[end:end+nl])) != 0 {
		return false
	}
	j.src = replace(j.src, start, end+nl+1, "")
	if m.comma < 0 && k > 0 {
		c := obj.members[k-1].comma
		j.src = replace(j.src, c, c+1, "")
	}
	return true
}

// member returns the last member named key, matching encoding/json's choice among duplicates.
func (o jsonObject) member(key string) (jsonMember, bool) {
	if k := o.index(key); k >= 0 {
		return o.members[k], true
	}
	return jsonMember{}, false
}

// index returns the position of the last member named key, or -1.
func (o jsonObject) index(key string) int {
	for k, m := range slices.Backward(o.members) {
		if m.key == key {
			return k
		}
	}
	return -1
}

// locateObject finds the object at path in a comment-stripped document.
func locateObject(plain []byte, path []string) (jsonObject, error) {
	pos := skipJSONSpace(plain, 0)
	for depth := 0; ; depth++ {
		if pos >= len(plain) || plain[pos] != '{' {
			return jsonObject{}, fmt.Errorf("vendorcfg: %s is not a JSON object", strings.Join(path[:depth], "."))
		}
		obj, err := readObject(plain, pos)
		if err != nil {
			return jsonObject{}, err
		}
		if depth == len(path) {
			return obj, nil
		}
		m, ok := obj.member(path[depth])
		if !ok {
			return jsonObject{}, fmt.Errorf("vendorcfg: no key %s", strings.Join(path[:depth+1], "."))
		}
		pos = m.valStart
	}
}

// readObject scans the object whose opening brace is at open; trailing commas are tolerated.
func readObject(b []byte, open int) (jsonObject, error) {
	obj := jsonObject{open: open}
	i := skipJSONSpace(b, open+1)
	for i < len(b) && b[i] != '}' {
		m, next, err := readMember(b, i)
		if err != nil {
			return jsonObject{}, err
		}
		obj.members = append(obj.members, m)
		i = next
	}
	if i >= len(b) {
		return jsonObject{}, errors.New("vendorcfg: unterminated JSON object")
	}
	obj.close = i
	return obj, nil
}

// readMember scans `"key": value[,]` at i and returns the offset of the next member or the closing brace.
func readMember(b []byte, i int) (jsonMember, int, error) {
	if b[i] != '"' {
		return jsonMember{}, 0, fmt.Errorf("vendorcfg: expected a JSON key at offset %d", i)
	}
	keyEnd := jsonStringEnd(b, i)
	var key string
	if err := json.Unmarshal(b[i:keyEnd], &key); err != nil {
		return jsonMember{}, 0, fmt.Errorf("vendorcfg: bad JSON key at offset %d: %w", i, err)
	}
	colon := skipJSONSpace(b, keyEnd)
	if colon >= len(b) || b[colon] != ':' {
		return jsonMember{}, 0, fmt.Errorf("vendorcfg: expected ':' at offset %d", colon)
	}
	vs := skipJSONSpace(b, colon+1)
	ve, err := jsonValueEnd(b, vs)
	if err != nil {
		return jsonMember{}, 0, err
	}
	m := jsonMember{key: key, keyStart: i, valStart: vs, valEnd: ve, comma: -1}
	next := skipJSONSpace(b, ve)
	if next < len(b) && b[next] == ',' {
		m.comma = next
		next = skipJSONSpace(b, next+1)
	}
	return m, next, nil
}

// jsonValueEnd returns the offset just past the value starting at i.
func jsonValueEnd(b []byte, i int) (int, error) {
	if i >= len(b) {
		return 0, errors.New("vendorcfg: JSON value expected at end of input")
	}
	switch b[i] {
	case '"':
		return jsonStringEnd(b, i), nil
	case '{', '[':
		return jsonContainerEnd(b, i)
	}
	j := i
	for j < len(b) && !strings.ContainsRune(",}] \t\r\n", rune(b[j])) {
		j++
	}
	if j == i {
		return 0, fmt.Errorf("vendorcfg: JSON value expected at offset %d", i)
	}
	return j, nil
}

// jsonContainerEnd returns the offset just past the object or array opening at i.
func jsonContainerEnd(b []byte, i int) (int, error) {
	depth := 0
	for j := i; j < len(b); j++ {
		switch b[j] {
		case '"':
			j = jsonStringEnd(b, j) - 1
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return j + 1, nil
			}
		}
	}
	return 0, errors.New("vendorcfg: unterminated JSON container")
}

// indentUnit guesses one indentation step from the root object's first member; two spaces by default.
func indentUnit(plain []byte) string {
	pos := skipJSONSpace(plain, 0)
	if pos >= len(plain) || plain[pos] != '{' {
		return "  "
	}
	obj, err := readObject(plain, pos)
	if err != nil || len(obj.members) == 0 {
		return "  "
	}
	indent := lineIndent(plain, obj.members[0].keyStart)
	if indent == "" || lineStart(plain, obj.members[0].keyStart) == lineStart(plain, pos) {
		return "  "
	}
	return indent
}

// renderMember renders `"key": value` with nested lines under indent.
func renderMember(key string, v any, indent, unit string) (string, error) {
	k, err := renderJSON(key, "", "")
	if err != nil {
		return "", err
	}
	val, err := renderJSON(v, indent, unit)
	if err != nil {
		return "", err
	}
	return k + ": " + val, nil
}

// renderJSON encodes v without HTML escaping; nested lines get indent plus unit steps, or one line when unit is "".
func renderJSON(v any, indent, unit string) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if unit != "" {
		enc.SetIndent(indent, unit)
	}
	if err := enc.Encode(v); err != nil {
		return "", fmt.Errorf("vendorcfg: encode JSON value: %w", err)
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}
