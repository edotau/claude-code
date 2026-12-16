package skilldoc

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"go.yaml.in/yaml/v4"
)

// SchemaRef is a path to a JSON Schema file, or an inline map of field to type expression.
type SchemaRef struct {
	Path   string
	Fields map[string]string
}

// IsZero reports an absent ref.
func (r SchemaRef) IsZero() bool { return r.Path == "" && r.Fields == nil }

// UnmarshalYAML reads a scalar as a path and a mapping as inline fields.
func (r *SchemaRef) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		r.Path = n.Value
		return nil
	case yaml.MappingNode:
		return n.Decode(&r.Fields)
	}
	return fmt.Errorf("schema ref must be a path or a mapping of field to type")
}

// Compile returns the JSON Schema; relative paths resolve against dir. A zero ref returns nil.
func (r SchemaRef) Compile(dir string) (*jsonschema.Schema, error) {
	switch {
	case r.Path != "":
		raw, err := os.ReadFile(filepath.Join(dir, r.Path))
		if err != nil {
			return nil, fmt.Errorf("skilldoc: %w", err)
		}
		var s jsonschema.Schema
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, fmt.Errorf("skilldoc: %s: %w", r.Path, err)
		}
		return &s, nil
	case r.Fields != nil:
		names := make([]string, 0, len(r.Fields))
		props := make(map[string]*jsonschema.Schema, len(r.Fields))
		for name, expr := range r.Fields {
			names = append(names, name)
			props[name] = typeSchema(expr)
		}
		sort.Strings(names)
		return &jsonschema.Schema{Type: "object", Properties: props, Required: names}, nil
	}
	return nil, nil
}

// typeSchema maps a type expression to a schema; a registered Go type name stays unconstrained.
func typeSchema(expr string) *jsonschema.Schema {
	expr = strings.TrimSpace(expr)
	if elem, ok := strings.CutPrefix(expr, "[]"); ok {
		return &jsonschema.Schema{Type: "array", Items: typeSchema(elem)}
	}
	if body, ok := strings.CutPrefix(expr, "{"); ok && strings.HasSuffix(body, "}") {
		return objectSchema(strings.TrimSuffix(body, "}"))
	}
	if strings.Contains(expr, "|") {
		var enum []any
		for v := range strings.SplitSeq(expr, "|") {
			enum = append(enum, strings.TrimSpace(v))
		}
		return &jsonschema.Schema{Enum: enum}
	}
	switch expr {
	case "string", "path":
		return &jsonschema.Schema{Type: "string"}
	case "int":
		return &jsonschema.Schema{Type: "integer"}
	case "bool":
		return &jsonschema.Schema{Type: "boolean"}
	}
	return &jsonschema.Schema{}
}

// objectSchema maps "name:type,name:type" to an object whose every named field is required.
func objectSchema(body string) *jsonschema.Schema {
	props := map[string]*jsonschema.Schema{}
	var names []string
	for field := range strings.SplitSeq(body, ",") {
		name, expr, ok := strings.Cut(field, ":")
		if name = strings.TrimSpace(name); ok && name != "" {
			props[name] = typeSchema(expr)
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return &jsonschema.Schema{Type: "object", Properties: props, Required: names}
}

// OutputSchema compiles the output schema of the stage ref ("key" or "parent/key"); nil when it has none.
func (d *Doc) OutputSchema(ref string) (*jsonschema.Schema, error) {
	st := d.StageByRef(ref)
	if st == nil {
		return nil, fmt.Errorf("skilldoc: no stage %q", ref)
	}
	return st.Output.Compile(d.Dir)
}
