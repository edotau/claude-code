package vendorcfg

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"go.yaml.in/yaml/v4"
)

// yamlSplicer edits block-style YAML by whole lines, using node positions from the parser.
type yamlSplicer struct {
	src []byte
}

func (y *yamlSplicer) bytes() []byte { return y.src }

// atomic reports a flow-style, aliased, anchored or merged mapping, which is rewritten whole.
func (y *yamlSplicer) atomic(path []string) bool {
	root, err := y.root()
	if err != nil {
		return true
	}
	_, val, err := yamlLookup(root, path)
	if err != nil || val == nil {
		return true
	}
	return yamlUnit(val)
}

// yamlUnit reports a node whose children cannot be edited line by line.
func yamlUnit(n *yaml.Node) bool {
	if n.Kind != yaml.MappingNode || n.Style&yaml.FlowStyle != 0 || n.Anchor != "" {
		return true
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == "<<" {
			return true
		}
	}
	return false
}

// set replaces the entry's lines, or appends a new entry after the parent mapping's last entry.
func (y *yamlSplicer) set(path []string, v any) error {
	root, err := y.root()
	if err != nil {
		return err
	}
	parent, err := blockParent(root, path)
	if err != nil {
		return err
	}
	name := path[len(path)-1]
	key, val := yamlPair(parent, name)
	replacing := key != nil
	if !replacing {
		key, val = parent.Content[len(parent.Content)-2], parent.Content[len(parent.Content)-1]
	}
	start, end, err := y.entrySpan(key, val)
	if err != nil {
		return err
	}
	text, err := renderYAMLEntry(name, v, strings.Repeat(" ", key.Column-1), yamlIndentUnit(root))
	if err != nil {
		return err
	}
	if !replacing {
		start = end // insert after the last entry, at its indentation
		if end > 0 && y.src[end-1] != '\n' {
			text = "\n" + text
		}
	}
	y.src = replace(y.src, start, end, text)
	return nil
}

// blockParent returns the non-empty block mapping holding path's last key.
func blockParent(root *yaml.Node, path []string) (*yaml.Node, error) {
	_, parent, err := yamlLookup(root, path[:len(path)-1])
	if err != nil {
		return nil, err
	}
	if parent == nil || yamlUnit(parent) || len(parent.Content) == 0 {
		return nil, errors.New("vendorcfg: YAML parent is not a block mapping")
	}
	return parent, nil
}

// del removes the entry's lines; a missing key is not an error.
func (y *yamlSplicer) del(path []string) error {
	root, err := y.root()
	if err != nil {
		return err
	}
	_, parent, err := yamlLookup(root, path[:len(path)-1])
	if err != nil || parent == nil {
		return err
	}
	key, val := yamlPair(parent, path[len(path)-1])
	if key == nil {
		return nil
	}
	if yamlUnit(parent) {
		return errors.New("vendorcfg: YAML parent is not a block mapping")
	}
	start, end, err := y.entrySpan(key, val)
	if err != nil {
		return err
	}
	y.src = replace(y.src, start, end, "")
	return nil
}

// root parses the single document and returns its top mapping.
func (y *yamlSplicer) root() (*yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(y.src, &doc); err != nil {
		return nil, err
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("vendorcfg: YAML document root is not a mapping")
	}
	return doc.Content[0], nil
}

// yamlLookup walks mapping keys from n; it returns nil nodes when a key is missing.
func yamlLookup(n *yaml.Node, path []string) (*yaml.Node, *yaml.Node, error) {
	var key *yaml.Node
	for _, name := range path {
		if n.Kind != yaml.MappingNode {
			return nil, nil, fmt.Errorf("vendorcfg: YAML %q is under a value that is not a mapping", name)
		}
		key, n = yamlPair(n, name)
		if key == nil {
			return nil, nil, nil
		}
	}
	return key, n, nil
}

// yamlPair returns the key and value nodes named name in mapping m.
func yamlPair(m *yaml.Node, name string) (*yaml.Node, *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Kind == yaml.ScalarNode && m.Content[i].Value == name {
			return m.Content[i], m.Content[i+1]
		}
	}
	return nil, nil
}

// entrySpan returns the offsets of the key line through its last more-indented line (or same-indent "- " item).
func (y *yamlSplicer) entrySpan(key, val *yaml.Node) (int, int, error) {
	starts := lineOffsets(y.src)
	first := key.Line - 1
	if first < 0 || first >= len(starts) {
		return 0, 0, errors.New("vendorcfg: YAML key position out of range")
	}
	indent := key.Column - 1
	if head := lineText(y.src, starts, first); len(head) < indent || strings.TrimLeft(head[:indent], " ") != "" {
		return 0, 0, errors.New("vendorcfg: YAML key does not start its line")
	}
	last := y.lastEntryLine(starts, first, indent, val.Kind == yaml.SequenceNode)
	end := len(y.src)
	if last < len(starts) {
		end = starts[last]
	}
	return starts[first], end, nil
}

// lastEntryLine returns the index after the entry's last content line; blank and comment lines never end it.
func (y *yamlSplicer) lastEntryLine(starts []int, first, indent int, seq bool) int {
	last := first + 1
	for l := first + 1; l < len(starts); l++ {
		text := lineText(y.src, starts, l)
		trimmed := strings.TrimLeft(text, " ")
		if strings.TrimSpace(trimmed) == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		ind := len(text) - len(trimmed)
		seqItem := seq && ind == indent && (trimmed == "-" || strings.HasPrefix(trimmed, "- "))
		if ind <= indent && !seqItem {
			break
		}
		last = l + 1
	}
	return last
}

// lineOffsets returns the offset of the first byte of every line.
func lineOffsets(src []byte) []int {
	starts := []int{0}
	for i, c := range src {
		if c == '\n' && i+1 < len(src) {
			starts = append(starts, i+1)
		}
	}
	return starts
}

// lineText returns line l without its newline.
func lineText(src []byte, starts []int, l int) string {
	end := len(src)
	if l+1 < len(starts) {
		end = starts[l+1]
	}
	return strings.TrimRight(string(src[starts[l]:end]), "\r\n")
}

// yamlIndentUnit guesses one indentation step from the first nested block mapping; two spaces by default.
func yamlIndentUnit(root *yaml.Node) int {
	for i := 0; i+1 < len(root.Content); i += 2 {
		key, val := root.Content[i], root.Content[i+1]
		if val.Kind == yaml.MappingNode && val.Style&yaml.FlowStyle == 0 && len(val.Content) > 0 {
			if step := val.Content[0].Column - key.Column; step > 0 {
				return step
			}
		}
	}
	return 2
}

// renderYAMLEntry renders `key: value` in block style, every line prefixed with indent.
func renderYAMLEntry(key string, v any, indent string, unit int) (string, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(unit)
	if err := enc.Encode(map[string]any{key: v}); err != nil {
		return "", fmt.Errorf("vendorcfg: encode YAML value: %w", err)
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	text := strings.TrimSuffix(buf.String(), "\n")
	return indent + indentLines(text, indent) + "\n", nil
}
