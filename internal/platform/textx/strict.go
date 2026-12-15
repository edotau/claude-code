package textx

import (
	"encoding/json"
	"slices"
)

// StrictSchema makes every property required and the optional ones nullable, as OpenAI strict output needs.
func StrictSchema(raw []byte) ([]byte, error) {
	var s map[string]any
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	strictNode(s)
	return json.Marshal(s)
}

func strictNode(s map[string]any) {
	if items, ok := s["items"].(map[string]any); ok {
		strictNode(items)
	}
	props, ok := s["properties"].(map[string]any)
	if !ok {
		return
	}
	required := stringSet(s["required"])
	keys := make([]string, 0, len(props))
	for k, v := range props {
		keys = append(keys, k)
		p, ok := v.(map[string]any)
		if !ok {
			continue
		}
		strictNode(p)
		if !slices.Contains(required, k) {
			nullable(p)
		}
	}
	slices.Sort(keys)
	s["required"] = keys
}

// nullable adds "null" to a property's type, or wraps a typeless one in anyOf with null.
func nullable(p map[string]any) {
	switch t := p["type"].(type) {
	case string:
		if t != "null" {
			p["type"] = []any{t, "null"}
		}
	case []any:
		if !slices.Contains(t, any("null")) {
			p["type"] = append(t, "null")
		}
	default:
		inner := make(map[string]any, len(p))
		for k, v := range p {
			inner[k] = v
			delete(p, k)
		}
		p["anyOf"] = []any{inner, map[string]any{"type": "null"}}
	}
	if enum, ok := p["enum"].([]any); ok && !slices.Contains(enum, any(nil)) {
		p["enum"] = append(enum, nil)
	}
}

// RelaxAnswer drops the nulls strict mode wrote for optional properties so the answer fits the original schema.
func RelaxAnswer(schema []byte, answer string) string {
	var s map[string]any
	var v any
	if json.Unmarshal(schema, &s) != nil || json.Unmarshal([]byte(answer), &v) != nil {
		return answer
	}
	dropOptionalNulls(s, v)
	out, err := json.Marshal(v)
	if err != nil {
		return answer
	}
	return string(out)
}

func dropOptionalNulls(s map[string]any, v any) {
	switch val := v.(type) {
	case []any:
		if items, ok := s["items"].(map[string]any); ok {
			for _, e := range val {
				dropOptionalNulls(items, e)
			}
		}
	case map[string]any:
		props, _ := s["properties"].(map[string]any)
		required := stringSet(s["required"])
		for k, e := range val {
			p, _ := props[k].(map[string]any)
			if e == nil && !slices.Contains(required, k) {
				delete(val, k)
				continue
			}
			if p != nil {
				dropOptionalNulls(p, e)
			}
		}
	}
}

func stringSet(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, e := range list {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
