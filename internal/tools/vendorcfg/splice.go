package vendorcfg

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"go.yaml.in/yaml/v4"

	"github.com/edotau/claude-code/internal/core/loss"
)

// Document formats a codec reads and writes.
const (
	FormatJSON  = "json"
	FormatJSONC = "jsonc" // JSON with // and /* */ comments and trailing commas
	FormatTOML  = "toml"
	FormatYAML  = "yaml"
)

// Remove, passed as the value to SpliceJSON, SpliceTOML or SpliceYAML, deletes the key at the path.
type Remove struct{}

// errNotSurgical means the edit could not be made in place, so the document would have to be re-marshalled.
var errNotSurgical = errors.New("vendorcfg: edit cannot be spliced in place")

// splicer edits one document in place; paths name object keys from the root.
type splicer interface {
	atomic(path []string) bool // the value at path is written as one unit, so its children cannot be edited alone
	set(path []string, v any) error
	del(path []string) error
	bytes() []byte
}

// newSplicer returns the in-place editor for the format.
func newSplicer(format string, doc []byte) (splicer, error) {
	switch format {
	case FormatJSON, FormatJSONC:
		return &jsonSplicer{src: slices.Clone(doc)}, nil
	case FormatTOML:
		return &tomlSplicer{src: slices.Clone(doc)}, nil
	case FormatYAML:
		return &yamlSplicer{src: slices.Clone(doc)}, nil
	}
	return nil, fmt.Errorf("vendorcfg: unknown format %q", format)
}

// ParseTree decodes a document into a generic tree; JSON numbers stay json.Number so 1 and 1.0 stay apart.
func ParseTree(format string, raw []byte) (map[string]any, error) {
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	tree := map[string]any{}
	if len(bytes.TrimSpace(raw)) == 0 {
		return tree, nil
	}
	var err error
	switch format {
	case FormatJSON, FormatJSONC:
		clean := StripJSONC(raw)
		if len(bytes.TrimSpace(clean)) == 0 {
			return tree, nil
		}
		dec := json.NewDecoder(bytes.NewReader(clean))
		dec.UseNumber()
		err = dec.Decode(&tree)
	case FormatTOML:
		err = toml.Unmarshal(raw, &tree)
	case FormatYAML:
		err = yaml.Unmarshal(raw, &tree)
	default:
		return nil, fmt.Errorf("vendorcfg: unknown format %q", format)
	}
	if err != nil {
		return nil, fmt.Errorf("vendorcfg: parse %s: %w", format, err)
	}
	if tree == nil {
		tree = map[string]any{}
	}
	return tree, nil
}

// MarshalTree writes a tree from scratch in the format; key order is sorted and comments are not kept.
func MarshalTree(format string, tree map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	switch format {
	case FormatJSON, FormatJSONC:
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(tree); err != nil {
			return nil, err
		}
	case FormatTOML:
		return marshalTOML(tree)
	case FormatYAML:
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(tree); err != nil {
			return nil, err
		}
		if err := enc.Close(); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("vendorcfg: unknown format %q", format)
	}
	return buf.Bytes(), nil
}

// SpliceTree edits only differing keys of existing in place; failing that it re-marshals and reports comment_lost.
func SpliceTree(format string, existing []byte, next map[string]any) ([]byte, loss.Report, error) {
	out, err := spliceTree(format, existing, next)
	if err == nil {
		return out, loss.Report{}, nil
	}
	if !errors.Is(err, errNotSurgical) {
		return nil, loss.Report{}, err
	}
	out, err = MarshalTree(format, next)
	if err != nil {
		return nil, loss.Report{}, err
	}
	lost := loss.Loss{Path: "", Kind: loss.CommentLost, Detail: "re-marshalled: the edit could not be spliced in place"}
	return out, loss.Report{Items: []loss.Loss{lost}}, nil
}

// spliceTree applies the differences between existing and next in place and checks the result decodes to next.
func spliceTree(format string, existing []byte, next map[string]any) ([]byte, error) {
	if len(bytes.TrimSpace(existing)) == 0 {
		if len(next) == 0 {
			return existing, nil
		}
		return MarshalTree(format, next)
	}
	old, err := ParseTree(format, existing)
	if err != nil {
		return nil, err
	}
	s, err := newSplicer(format, existing)
	if err != nil {
		return nil, err
	}
	if err := applyTree(s, nil, old, next); err != nil {
		return nil, fmt.Errorf("%w: %w", errNotSurgical, err)
	}
	out := s.bytes()
	got, err := ParseTree(format, out)
	if err != nil || !same(got, next) {
		return nil, fmt.Errorf("%w: spliced document does not decode to the wanted tree", errNotSurgical)
	}
	return out, nil
}

// applyTree walks both trees, deleting, inserting and replacing only where values differ.
func applyTree(s splicer, path []string, old, next any) error {
	om, oldMap := old.(map[string]any)
	nm, nextMap := next.(map[string]any)
	if !oldMap || !nextMap || (len(path) > 0 && s.atomic(path)) {
		if same(old, next) {
			return nil
		}
		if len(path) == 0 {
			return errors.New("vendorcfg: document root must be an object")
		}
		return s.set(path, next)
	}
	return applyMembers(s, path, om, nm)
}

// applyMembers deletes keys missing from next, then inserts or recurses into the rest, both in key order.
func applyMembers(s splicer, path []string, om, nm map[string]any) error {
	for _, k := range slices.Sorted(maps.Keys(om)) {
		if _, keep := nm[k]; keep {
			continue
		}
		if err := s.del(child(path, k)); err != nil {
			return err
		}
	}
	for _, k := range slices.Sorted(maps.Keys(nm)) {
		ov, had := om[k]
		var err error
		if had {
			err = applyTree(s, child(path, k), ov, nm[k])
		} else {
			err = s.set(child(path, k), nm[k])
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// child returns path extended by key without aliasing the caller's backing array.
func child(path []string, key string) []string {
	return append(slices.Clip(path), key)
}

// same compares two decoded values by their canonical JSON form, so int 1, int64 1 and json.Number "1" agree.
func same(a, b any) bool {
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return reflect.DeepEqual(a, b)
	}
	return bytes.Equal(ja, jb)
}

// SpliceJSON sets, or with Remove{} deletes, the key at path in JSON/JSONC, keeping all other bytes and comments.
func SpliceJSON(doc []byte, path []string, value any) ([]byte, error) {
	return spliceOne(FormatJSONC, doc, path, value)
}

// SpliceTOML sets or, with Remove{}, deletes the key at path in a TOML document in place.
func SpliceTOML(doc []byte, path []string, value any) ([]byte, error) {
	return spliceOne(FormatTOML, doc, path, value)
}

// SpliceYAML sets or, with Remove{}, deletes the key at path in a YAML document in place.
func SpliceYAML(doc []byte, path []string, value any) ([]byte, error) {
	return spliceOne(FormatYAML, doc, path, value)
}

// spliceOne edits one path; it refuses rather than re-marshal, so the caller never loses comments silently.
func spliceOne(format string, doc []byte, path []string, value any) ([]byte, error) {
	if len(path) == 0 {
		return nil, errors.New("vendorcfg: splice needs a non-empty key path")
	}
	tree, err := ParseTree(format, doc)
	if err != nil {
		return nil, err
	}
	next := copyTree(tree).(map[string]any)
	setPath(next, path, value)
	return spliceTree(format, doc, next)
}

// setPath stores value at path, creating objects on the way; Remove{} deletes the last key.
func setPath(tree map[string]any, path []string, value any) {
	m := tree
	for _, k := range path[:len(path)-1] {
		sub, ok := m[k].(map[string]any)
		if !ok {
			sub = map[string]any{}
			m[k] = sub
		}
		m = sub
	}
	last := path[len(path)-1]
	if _, remove := value.(Remove); remove {
		delete(m, last)
		return
	}
	m[last] = value
}

// copyTree deep-copies the maps and slices of a decoded tree; scalars are shared.
func copyTree(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = copyTree(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = copyTree(val)
		}
		return out
	}
	return v
}

// lineStart returns the offset of the first byte of the line holding pos.
func lineStart(src []byte, pos int) int {
	return bytes.LastIndexByte(src[:pos], '\n') + 1
}

// lineIndent returns the leading spaces and tabs of the line holding pos.
func lineIndent(src []byte, pos int) string {
	start := lineStart(src, pos)
	end := start
	for end < len(src) && (src[end] == ' ' || src[end] == '\t') {
		end++
	}
	return string(src[start:end])
}

// replace returns src with src[start:end] replaced by text.
func replace(src []byte, start, end int, text string) []byte {
	out := make([]byte, 0, len(src)-(end-start)+len(text))
	out = append(out, src[:start]...)
	out = append(out, text...)
	return append(out, src[end:]...)
}

// indentLines prefixes every line after the first with indent, leaving blank lines empty.
func indentLines(text, indent string) string {
	lines := strings.Split(text, "\n")
	for i := 1; i < len(lines); i++ {
		if lines[i] != "" {
			lines[i] = indent + lines[i]
		}
	}
	return strings.Join(lines, "\n")
}
