package assets

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/platform/severity"
)

type BriefFrame struct {
	Agent, Role, OwnedLine, Objective, Context, Method, Acceptance, Verify, Report, Task, ReportsDir string
	RoleTitle, RoleObjective, RoleExtra                                                              string
	RoleRules                                                                                        []string
	Rtk                                                                                              bool   // the rtk shell-output line shows
	Handback                                                                                         string // "tool", "json" or "": how the return contract is asked
}

var briefTemplates = loadTemplates("brief/*.tmpl")

func renderBriefText(name string, input any) string { return renderFrom(briefTemplates(), name, input) }

// PiHandback is Pi's handback-tool return contract; a broken embedded schema panics like a missing template.
func PiHandback() string {
	shape, err := handbackShape()
	if err != nil {
		panic("assets: " + err.Error())
	}
	return renderBriefText("brief/handback", tmplFields{"HandbackTool": true, "HandbackBlock": false, "HandbackShape": shape})
}

func BriefBody(in BriefFrame) (string, error) {
	shape, err := handbackShape()
	if err != nil {
		return "", err
	}
	handback := cmp.Or(in.Handback, map[bool]string{true: "tool"}[in.Agent == "pi"])
	return renderBriefText("brief.tmpl", tmplFields{
		"Agent": in.Agent, "Role": in.Role, "OwnedLine": in.OwnedLine, "Objective": in.Objective, "Context": in.Context,
		"Method": in.Method, "Acceptance": in.Acceptance, "Verify": in.Verify, "Report": in.Report, "Task": in.Task,
		"ReportsDir": in.ReportsDir, "RoleTitle": in.RoleTitle, "RoleObjective": in.RoleObjective, "RoleRules": in.RoleRules,
		"RoleExtra": in.RoleExtra, "Rtk": in.Rtk, "Handback": handback, "HandbackTool": handback == "tool", "HandbackBlock": false,
		"HandbackShape": shape,
	}), nil
}

func ReviewLoop() string { return string(read("brief/review-loop.txt")) }

func LoopPlanner(goal string, round, limit, maxParts, maxID, digestChars int, digest string) string {
	return renderBriefText("loop-planner.tmpl", tmplFields{
		"Goal": goal, "Round": round, "Max": limit, "MaxParts": maxParts, "MaxID": maxID,
		"DigestChars": digestChars, "Digest": digest,
	})
}

// LensTable is the concept-review lens list: id, title, objective, questions and extra text per lens.
func LensTable() []byte { return read("brief/lenses.json") }

// RoleTable is the brief role list: id, title, mode, method, read_only, objective, rules and extra text per role.
func RoleTable() []byte { return read("brief/roles.json") }

// LensPrompt is the prompt of one concept-review lens.
func LensPrompt(title, objective string, questions []string, extra string) string {
	return renderBriefText("lens.tmpl", tmplFields{
		"Title": title, "Objective": objective, "Questions": questions, "Extra": extra, "Scale": severity.Summary,
	})
}

func ReviewNeutral() string { return string(read("brief/review-neutral.txt")) }

func ReviewAdversarial(clean string) string {
	return renderBriefText("review-adversarial.tmpl", tmplFields{"Clean": clean, "Scale": severity.Summary})
}

func ReviewSpec() string {
	return renderBriefText("review-spec.tmpl", tmplFields{"Scale": severity.Summary})
}

func TakeoverBrief(agentName, cut, task string, partialBytes int, partial string) string {
	return renderBriefText("takeover.tmpl", tmplFields{
		"Agent": agentName, "Cut": cut, "Task": task, "Bytes": partialBytes, "Partial": partial,
	})
}

// HandbackSchemaSnapshot is wire.HandbackSchema(true), written by `claude-code index --write`.
func HandbackSchemaSnapshot() []byte { return read("brief/handback.schema.json") }

// handbackShape is the snapshot's one-line example, computed once; an error is a broken generated asset.
var handbackShape = sync.OnceValues(func() (string, error) {
	shape, err := schemaExample(HandbackSchemaSnapshot())
	if err != nil {
		return "", fmt.Errorf("brief/handback.schema.json: %w", err)
	}
	return shape, nil
})

// schemaExample is one compact JSON line showing schema's shape: arrays as arrays, an enum as "a|b".
func schemaExample(schema []byte) (string, error) {
	var m map[string]any
	if err := json.Unmarshal(schema, &m); err != nil {
		return "", err
	}
	return exampleOf(m)
}

var scalarExamples = map[string]string{"integer": "0", "number": "0", "boolean": "false", "string": `""`}

// exampleOf fails on any construct it does not render (a type list, anyOf, oneOf, allOf, $ref) rather than guess.
func exampleOf(m map[string]any) (string, error) {
	for _, k := range []string{"anyOf", "oneOf", "allOf", "$ref"} {
		if _, ok := m[k]; ok {
			return "", fmt.Errorf("schema construct %s is not rendered", k)
		}
	}
	typ, _ := m["type"].(string) // a type list or no type falls through to the error below
	if enum, ok := m["enum"].([]any); ok && typ != "" {
		vals := make([]string, len(enum))
		for i, e := range enum {
			vals[i] = fmt.Sprint(e)
		}
		return jsonQuote(strings.Join(vals, "|")), nil
	}
	switch typ {
	case "object":
		return objectExample(m)
	case "array":
		return arrayExample(m)
	}
	if ex, ok := scalarExamples[typ]; ok {
		return ex, nil
	}
	return "", fmt.Errorf("schema type %v is not rendered", m["type"])
}

// jsonQuote is s as a JSON string; strconv.Quote writes Go escapes such as \x that JSON lacks.
func jsonQuote(s string) string {
	b, _ := json.Marshal(s) // a string always marshals
	return string(b)
}

// arrayExample shows one item for an array of objects and [] otherwise, so a model never copies a blank entry.
func arrayExample(m map[string]any) (string, error) {
	item, ok := m["items"].(map[string]any)
	if !ok {
		return "", errors.New("array without an items schema")
	}
	ex, err := exampleOf(item)
	if err != nil || item["type"] != "object" {
		return "[]", err
	}
	return "[" + ex + "]", nil
}

// objectExample lists the required keys in schema order, then the optional ones sorted.
func objectExample(m map[string]any) (string, error) {
	props, _ := m["properties"].(map[string]any)
	req, _ := m["required"].([]any)
	var keys []string
	for _, k := range req {
		name, _ := k.(string)
		if props[name] == nil {
			return "", fmt.Errorf("required %v has no property schema", k)
		}
		keys = append(keys, name)
	}
	for _, k := range slices.Sorted(maps.Keys(props)) {
		if !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	parts := make([]string, len(keys))
	for i, k := range keys {
		sub, ok := props[k].(map[string]any)
		if !ok {
			return "", fmt.Errorf("property %s is not a schema object", k)
		}
		ex, err := exampleOf(sub)
		if err != nil {
			return "", fmt.Errorf("%s: %w", k, err)
		}
		parts[i] = jsonQuote(k) + ":" + ex
	}
	return "{" + strings.Join(parts, ",") + "}", nil
}
