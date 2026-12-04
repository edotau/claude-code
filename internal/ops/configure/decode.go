package configure

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"

	"go.yaml.in/yaml/v4"
)

// DecodeError carries a location without echoing a possibly sensitive scalar value.
type DecodeError struct {
	Key    string
	Line   int
	Reason string
}

func (e *DecodeError) Error() string {
	return fmt.Sprintf("configure: key %q at line %d: %s", e.Key, e.Line, e.Reason)
}

func nodeError(n *yaml.Node, path, reason string) error {
	return &DecodeError{Key: path, Line: n.Line, Reason: reason}
}

func parseYAML(text []byte) (*yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(text))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		return nil, syntaxError(err)
	}
	var trailing yaml.Node
	if err := dec.Decode(&trailing); err != io.EOF {
		if err != nil {
			return nil, syntaxError(err)
		}
		return nil, nodeError(&trailing, "$", "expected one YAML document")
	}
	if len(doc.Content) != 1 {
		return nil, errors.New("configure: empty YAML document")
	}
	return doc.Content[0], nil
}

// Parser diagnostics may contain input values, so only their line prefix crosses this boundary.
func syntaxError(err error) error {
	var line int
	if _, scanErr := fmt.Sscanf(err.Error(), "yaml: line %d:", &line); scanErr != nil {
		line = 1
	}
	return &DecodeError{Key: "$", Line: line, Reason: "invalid or empty YAML"}
}

func checkType(n *yaml.Node, t reflect.Type, path string) error {
	if n.Tag == "!!null" && nullable(t) {
		return nil
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() == reflect.Interface {
		_, err := encodeNode(n, path)
		return err
	}
	if reflect.PointerTo(t).Implements(reflect.TypeFor[json.Unmarshaler]()) {
		return checkScalar(n, t, path)
	}
	switch t.Kind() {
	case reflect.Struct:
		return checkFields(n, jsonFields(t), path)
	case reflect.Map:
		return checkMap(n, t.Elem(), path)
	case reflect.Slice:
		return checkSequence(n, t.Elem(), path)
	default:
		return checkScalar(n, t, path)
	}
}

func nullable(t reflect.Type) bool {
	return t.Kind() == reflect.Pointer || t.Kind() == reflect.Map || t.Kind() == reflect.Slice
}

func checkSequence(n *yaml.Node, element reflect.Type, path string) error {
	if n.Kind != yaml.SequenceNode {
		return nodeError(n, path, "expected array")
	}
	for i, child := range n.Content {
		if err := checkType(child, element, fmt.Sprintf("%s[%d]", path, i)); err != nil {
			return err
		}
	}
	return nil
}

func checkScalar(n *yaml.Node, t reflect.Type, path string) error {
	if n.Kind != yaml.ScalarNode || n.Tag == "!!null" {
		return nodeError(n, path, "expected "+t.String())
	}
	raw, err := encodeNode(n, path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, reflect.New(t).Interface()); err != nil {
		return nodeError(n, path, "expected "+t.String())
	}
	return nil
}

func jsonFields(t reflect.Type) map[string]reflect.Type {
	fields := make(map[string]reflect.Type)
	for field := range t.Fields() {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if !field.IsExported() || name == "-" {
			continue
		}
		if name == "" {
			name = field.Name
		}
		fields[name] = field.Type
	}
	return fields
}

func checkFields(n *yaml.Node, fields map[string]reflect.Type, path string) error {
	if err := checkKeys(n, path); err != nil {
		return err
	}
	for i := 0; i < len(n.Content); i += 2 {
		key, value := n.Content[i], n.Content[i+1]
		childPath := path + "." + key.Value
		t, ok := fields[key.Value]
		if !ok {
			return nodeError(key, childPath, "unknown key")
		}
		if err := checkType(value, t, childPath); err != nil {
			return err
		}
	}
	return nil
}

func checkMap(n *yaml.Node, element reflect.Type, path string) error {
	if err := checkKeys(n, path); err != nil {
		return err
	}
	for i := 0; i < len(n.Content); i += 2 {
		if err := checkType(n.Content[i+1], element, path+"."+n.Content[i].Value); err != nil {
			return err
		}
	}
	return nil
}

func checkKeys(n *yaml.Node, path string) error {
	if n.Kind != yaml.MappingNode {
		return nodeError(n, path, "expected object")
	}
	seen := make(map[string]bool)
	for i := 0; i < len(n.Content); i += 2 {
		key := n.Content[i]
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
			return nodeError(key, path, "expected string key")
		}
		if seen[key.Value] {
			return nodeError(key, path+"."+key.Value, "duplicate key")
		}
		seen[key.Value] = true
	}
	return nil
}

// Encoding nodes directly keeps declaration order and integer precision, unlike a map[string]any round-trip.
func encodeNode(n *yaml.Node, path string) (json.RawMessage, error) {
	switch n.Kind {
	case yaml.MappingNode:
		return encodeMapping(n, path)
	case yaml.SequenceNode:
		parts := make([]json.RawMessage, 0, len(n.Content))
		for i, child := range n.Content {
			raw, err := encodeNode(child, fmt.Sprintf("%s[%d]", path, i))
			if err != nil {
				return nil, err
			}
			parts = append(parts, raw)
		}
		return json.Marshal(parts)
	case yaml.ScalarNode:
		return encodeScalar(n, path)
	default:
		return nil, nodeError(n, path, "expected a JSON-compatible YAML value, not an alias")
	}
}

func encodeMapping(n *yaml.Node, path string) (json.RawMessage, error) {
	if err := checkKeys(n, path); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	out.WriteByte('{')
	for i := 0; i < len(n.Content); i += 2 {
		key := n.Content[i].Value
		raw, err := encodeNode(n.Content[i+1], path+"."+key)
		if err != nil {
			return nil, err
		}
		name, err := json.Marshal(key)
		if err != nil {
			return nil, err
		}
		if i > 0 {
			out.WriteByte(',')
		}
		out.Write(name)
		out.WriteByte(':')
		out.Write(raw)
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}

func encodeScalar(n *yaml.Node, path string) (json.RawMessage, error) {
	// JSON number spelling survives without float64 rounding; YAML-only spellings use the YAML decoder below.
	if (n.Tag == "!!int" || n.Tag == "!!float") && json.Valid([]byte(n.Value)) {
		return json.RawMessage(n.Value), nil
	}
	var value any
	switch n.Tag {
	case "!!str", "!!timestamp":
		value = n.Value
	case "!!null":
		value = nil
	case "!!bool", "!!int", "!!float":
		if err := n.Decode(&value); err != nil {
			return nil, nodeError(n, path, "invalid scalar")
		}
	default:
		return nil, nodeError(n, path, "expected JSON scalar")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, nodeError(n, path, "expected finite JSON number")
	}
	return raw, nil
}
