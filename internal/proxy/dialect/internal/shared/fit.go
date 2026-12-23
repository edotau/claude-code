package shared

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
)

// CapTokens lowers each named top-level token field above limit to limit; other bodies come back as the same bytes.
func CapTokens(body []byte, limit int, wire route.Wire, keys ...string) ([]byte, loss.Report) {
	var rep loss.Report
	if limit <= 0 || !needsTokenCap(body, limit, keys) {
		return body, rep
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil {
		return body, rep
	}
	for _, key := range keys {
		var asked int
		if json.Unmarshal(doc[key], &asked) != nil || asked <= limit {
			continue
		}
		enc, err := json.Marshal(limit)
		if err != nil {
			return body, loss.Report{}
		}
		doc[key] = enc
		Note(&rep, wire, key, loss.Degraded, "lowered to the model's max_output")
	}
	return Refit(body, doc, rep)
}

// Refit renders doc when rep records a change; an unchanged or unrenderable body keeps its bytes.
func Refit(body []byte, doc map[string]json.RawMessage, rep loss.Report) ([]byte, loss.Report) {
	if rep.Empty() {
		return body, rep
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return body, loss.Report{}
	}
	return out, rep
}

// DropSchemaKeywords drops keywords from tool parameter schemas, keeping numbers exact; unchanged bodies keep bytes.
func DropSchemaKeywords(body []byte, drop []string, wire route.Wire) ([]byte, loss.Report) {
	var rep loss.Report
	var doc map[string]json.RawMessage
	if len(drop) == 0 || json.Unmarshal(body, &doc) != nil || len(doc["tools"]) == 0 {
		return body, rep
	}
	dec := json.NewDecoder(bytes.NewReader(doc["tools"]))
	dec.UseNumber()
	var tools []map[string]any
	if dec.Decode(&tools) != nil {
		return body, rep
	}
	dropped := map[string]bool{}
	for _, t := range tools {
		if fn, ok := t["function"].(map[string]any); ok {
			fn["parameters"] = pruneSchema(fn["parameters"], drop, dropped)
		}
	}
	if len(dropped) == 0 {
		return body, rep
	}
	enc, err := json.Marshal(tools)
	if err != nil {
		return body, rep
	}
	doc["tools"] = enc
	out, err := json.Marshal(doc)
	if err != nil {
		return body, rep
	}
	names := make([]string, 0, len(dropped))
	for k := range dropped {
		names = append(names, k)
	}
	slices.Sort(names)
	Note(&rep, wire, "tools[].function.parameters", loss.Dropped, "schema keywords the model rejects: "+strings.Join(names, ", "))
	return out, rep
}

func needsTokenCap(body []byte, limit int, keys []string) bool {
	exceeds := false
	remaining := len(keys)
	ok := ScanTopLevel(body, func(k, v []byte, _, _ int) bool {
		for _, key := range keys {
			if KeyEquals(k, key) {
				remaining--
				var asked int
				if json.Unmarshal(v, &asked) == nil && asked > limit {
					exceeds = true
					return false
				}
				return remaining > 0
			}
		}
		return true
	})
	return (!ok && remaining == len(keys)) || exceeds
}

// schemaMaps hold property names, not keywords: their keys stay and each value is a schema.
var schemaMaps = []string{"properties", "patternProperties", "$defs", "definitions", "dependentSchemas", "dependencies"}

// instanceData hold example values, not schemas; a key inside them is never a keyword.
var instanceData = []string{"enum", "const", "default", "examples", "required"}

// pruneSchema edits the freshly decoded tree in place; it never touches the caller's bytes.
func pruneSchema(v any, drop []string, dropped map[string]bool) any {
	switch s := v.(type) {
	case []any:
		for i := range s {
			s[i] = pruneSchema(s[i], drop, dropped)
		}
	case map[string]any:
		for k, child := range s {
			switch {
			case slices.Contains(drop, k):
				delete(s, k)
				dropped[k] = true
			case slices.Contains(schemaMaps, k):
				pruneNamed(child, drop, dropped)
			case !slices.Contains(instanceData, k):
				s[k] = pruneSchema(child, drop, dropped)
			}
		}
	}
	return v
}

func pruneNamed(v any, drop []string, dropped map[string]bool) {
	if m, ok := v.(map[string]any); ok {
		for name, sub := range m {
			m[name] = pruneSchema(sub, drop, dropped)
		}
	}
}
