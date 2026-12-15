package textx

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// maxProblems bounds how many schema problems one message lists, so the fix stays readable.
const maxProblems = 12

// SchemaShape draws a JSON Schema as the object to fill in, such as {"status": "DONE|BLOCKED", "files": ["<string>"]}.
func SchemaShape(schema []byte) string {
	var s map[string]any
	if json.Unmarshal(schema, &s) != nil {
		return ""
	}
	return shapeOf(s)
}

func shapeOf(s map[string]any) string {
	if enum, ok := s["enum"].([]any); ok {
		words := make([]string, 0, len(enum))
		for _, e := range enum {
			if e != nil {
				words = append(words, fmt.Sprint(e))
			}
		}
		return `"` + strings.Join(words, "|") + `"`
	}
	switch schemaType(s) {
	case "object":
		props, _ := s["properties"].(map[string]any)
		required := stringSet(s["required"])
		var parts []string
		for _, key := range slices.Sorted(maps.Keys(props)) {
			p, _ := props[key].(map[string]any)
			part := fmt.Sprintf("%q: %s", key, shapeOf(p))
			if !slices.Contains(required, key) {
				part += " (optional)"
			}
			parts = append(parts, part)
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case "array":
		items, _ := s["items"].(map[string]any)
		return "[" + shapeOf(items) + "]"
	case "":
		return "<any>"
	default:
		return "<" + schemaType(s) + ">"
	}
}

func schemaType(s map[string]any) string {
	switch t := s["type"].(type) {
	case string:
		return t
	case []any:
		for _, e := range t {
			if name, ok := e.(string); ok && name != "null" {
				return name
			}
		}
	}
	return ""
}

// SchemaProblems names every field of raw that does not fit schema, with what was wanted and what came.
func SchemaProblems(raw, schema []byte) []string {
	var s map[string]any
	var v any
	if json.Unmarshal(schema, &s) != nil || json.Unmarshal(raw, &v) != nil {
		return nil
	}
	out := problemsOf("", s, v)
	if len(out) > maxProblems {
		out = append(out[:maxProblems:maxProblems], fmt.Sprintf("and %d more", len(out)-maxProblems))
	}
	return out
}

func problemsOf(at string, s map[string]any, v any) []string {
	name := strings.TrimPrefix(at, ".")
	if name == "" {
		name = "the object"
	}
	if !typeFits(s, v) {
		return []string{fmt.Sprintf("%s: want %s, got %s", name, shapeOf(s), Truncate(compactJSON(v), 80))}
	}
	if enum, ok := s["enum"].([]any); ok && !slices.Contains(enum, v) {
		return []string{fmt.Sprintf("%s: want one of %s, got %s", name, shapeOf(s), Truncate(compactJSON(v), 80))}
	}
	switch val := v.(type) {
	case map[string]any:
		return objectProblems(at, s, val)
	case []any:
		items, _ := s["items"].(map[string]any)
		var out []string
		for i, e := range val {
			if items != nil {
				out = append(out, problemsOf(fmt.Sprintf("%s[%d]", at, i), items, e)...)
			}
		}
		return out
	}
	return nil
}

func objectProblems(at string, s, val map[string]any) []string {
	props, _ := s["properties"].(map[string]any)
	var out []string
	for _, key := range stringSet(s["required"]) {
		if _, ok := val[key]; !ok {
			p, _ := props[key].(map[string]any)
			out = append(out, fmt.Sprintf("%s: missing, want %s", strings.TrimPrefix(at+"."+key, "."), shapeOf(p)))
		}
	}
	for _, key := range slices.Sorted(maps.Keys(val)) {
		p, known := props[key].(map[string]any)
		switch {
		case known:
			out = append(out, problemsOf(at+"."+key, p, val[key])...)
		case s["additionalProperties"] == false:
			out = append(out, fmt.Sprintf("%s: not a field of the schema; move it into a field that is", strings.TrimPrefix(at+"."+key, ".")))
		}
	}
	return out
}

func typeFits(s map[string]any, v any) bool {
	var names []string
	switch t := s["type"].(type) {
	case string:
		names = []string{t}
	case []any:
		names = stringSet(t)
	}
	if len(names) == 0 {
		return true
	}
	return slices.ContainsFunc(names, func(name string) bool { return isJSONType(name, v) })
}

func isJSONType(name string, v any) bool {
	switch val := v.(type) {
	case nil:
		return name == "null"
	case bool:
		return name == "boolean"
	case string:
		return name == "string"
	case float64:
		return name == "number" || name == "integer" && val == float64(int64(val))
	case []any:
		return name == "array"
	case map[string]any:
		return name == "object"
	}
	return false
}

func compactJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(raw)
}
