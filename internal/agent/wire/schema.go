package wire

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/big"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/schemas"
)

// errSchema marks an answer that is not JSON satisfying the requested schema; the envelope kind is "schema".
var errSchema = errors.New("schema")

// IsSchemaError reports whether err is an answer the requested schema refused.
func IsSchemaError(err error) bool { return errors.Is(err, errSchema) }

// SchemaInstruction is the one line that asks an agent without a native flag for schema-shaped JSON.
func SchemaInstruction(schema string) string {
	return assets.AgentSchemaInstruction(compactJSON(schema))
}

func compactJSON(s string) string {
	var b bytes.Buffer
	if json.Compact(&b, []byte(s)) != nil {
		return s
	}
	return b.String()
}

// Structured parses the answer as JSON and checks it against schema (stdlib-only: type, required, properties, items).
func Structured(answer, schema string) (raw json.RawMessage, unchecked []string, err error) {
	span := jsonSpan(answer)
	v, err := decodeExact(span)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: answer is not JSON: %v", errSchema, err)
	}
	sch, err := decodeExact(schema)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: unreadable schema: %v", errSchema, err)
	}
	if err = schemaShape(sch); err != nil {
		return nil, nil, fmt.Errorf("%w: malformed schema: %v", errSchema, err)
	}
	skipped := map[string]bool{}
	collectUnchecked(sch, skipped)
	var dropped []string
	if v = pruneExtras("answer", v, sch, &dropped); len(dropped) > 0 {
		for _, d := range dropped {
			skipped["dropped "+d] = true
		}
		if span, err = encodeExact(v); err != nil {
			return nil, nil, fmt.Errorf("%w: %v", errSchema, err)
		}
	}
	if err = checkSchema("answer", v, sch); err != nil {
		return nil, nil, fmt.Errorf("%w: %v", errSchema, err)
	}
	return json.RawMessage(span), slices.Sorted(maps.Keys(skipped)), nil
}

var decodeSchemas sync.Map // reflect.Type -> schema string

// Decode checks answer against SchemaFor[T]() via Structured and unmarshals the checked document into T.
func Decode[T any](answer string) (T, []string, error) {
	var v T
	t := reflect.TypeFor[T]()
	s, ok := decodeSchemas.Load(t)
	if !ok {
		s, _ = decodeSchemas.LoadOrStore(t, SchemaFor[T]())
	}
	raw, unchecked, err := Structured(answer, s.(string))
	if err != nil {
		return v, nil, err
	}
	return v, unchecked, json.Unmarshal(raw, &v)
}

func encodeExact(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}

// optionalNull reports a null value on a declared property that is not required; it counts as absent.
func optionalNull(m, props map[string]any, k string, val any) bool {
	req, _ := m["required"].([]any)
	return val == nil && props[k] != nil && !slices.Contains(req, any(k))
}

// pruneExtras returns v without the keys an additionalProperties:false object does not declare; dropped names them.
func pruneExtras(path string, v, sch any, dropped *[]string) any {
	m, _ := sch.(map[string]any)
	switch x := v.(type) {
	case map[string]any:
		props, _ := m["properties"].(map[string]any)
		out := make(map[string]any, len(x))
		for k, val := range x {
			if optionalNull(m, props, k, val) {
				*dropped = append(*dropped, path+"."+k+" (null)")
				continue
			}
			if _, declared := props[k]; !declared && m["additionalProperties"] == false {
				*dropped = append(*dropped, path+"."+k)
				continue
			}
			out[k] = pruneExtras(path+"."+k, val, cmp.Or(props[k], m["additionalProperties"]), dropped)
		}
		return out
	case []any:
		item, isSchema := m["items"].(map[string]any)
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = e
			if isSchema {
				out[i] = pruneExtras(path+"[]", e, item, dropped)
			}
		}
		return out
	}
	return v
}

// decodeExact decodes one JSON value with numbers kept as json.Number, so no integer loses precision.
func decodeExact(s string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data after the JSON value")
	}
	return v, nil
}

// jsonEqual is enum equality: numbers compare by exact value (1 == 1.0), everything else structurally.
func jsonEqual(a, b any) bool {
	switch x := a.(type) {
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return false
		}
		rx, okx := new(big.Rat).SetString(string(x))
		ry, oky := new(big.Rat).SetString(string(y))
		return okx && oky && rx.Cmp(ry) == 0
	case []any:
		y, ok := b.([]any)
		return ok && slices.EqualFunc(x, y, jsonEqual)
	case map[string]any:
		y, ok := b.(map[string]any)
		return ok && maps.EqualFunc(x, y, jsonEqual)
	}
	return a == b
}

// schemaKnown are the keywords checkSchema enforces; schemaNotes only annotate. Every other keyword is unchecked.
var (
	schemaKnown = map[string]bool{"type": true, "required": true, "properties": true, "items": true, "additionalItems": true, "enum": true,
		"additionalProperties": true}
	schemaNotes = map[string]bool{"$schema": true, "$id": true, "title": true, "description": true, "default": true, "examples": true,
		"$comment": true, "$defs": true, "definitions": true}
)

func checkSchema(path string, v, sch any) error {
	if b, ok := sch.(bool); ok && !b {
		return fmt.Errorf("%s is forbidden by the schema (false)", path)
	}
	m, ok := sch.(map[string]any)
	if !ok {
		return nil // a true or absent schema allows any value
	}
	if err := checkTypeEnum(path, v, m); err != nil {
		return err
	}
	switch x := v.(type) {
	case map[string]any:
		return checkSchemaObject(path, x, m)
	case []any:
		return checkSchemaArray(path, x, m)
	}
	return nil
}

// checkTypeEnum enforces a schema's type and enum keywords on v.
func checkTypeEnum(path string, v any, m map[string]any) error {
	if t, ok := m["type"]; ok && !typeMatches(v, t) {
		return fmt.Errorf("%s is %s, schema wants %v", path, jsonTypeName(v), t)
	}
	if enum, ok := m["enum"].([]any); ok && !slices.ContainsFunc(enum, func(e any) bool { return jsonEqual(e, v) }) {
		return fmt.Errorf("%s is not one of the schema's enum values", path)
	}
	return nil
}

// checkSchemaArray checks each element against items, or against its position when items is a tuple (draft-07).
func checkSchemaArray(path string, values []any, m map[string]any) error {
	items := m["items"]
	tuple, isTuple := items.([]any)
	for i, el := range values {
		sch := items
		if isTuple { // past the tuple, additionalItems governs; absent means any
			sch = m["additionalItems"]
			if i < len(tuple) {
				sch = tuple[i]
			}
		}
		if err := checkSchema(fmt.Sprintf("%s[%d]", path, i), el, sch); err != nil {
			return err
		}
	}
	return nil
}

// checkSchemaObject enforces required, then each declared property in key order.
func checkSchemaObject(path string, x, m map[string]any) error {
	if req, ok := m["required"].([]any); ok {
		for _, k := range req {
			if name, isStr := k.(string); isStr { // "" is a valid property name, so it is checked too
				if _, ok := x[name]; !ok {
					return fmt.Errorf("%s: missing required key %q", path, name)
				}
			}
		}
	}
	props, _ := m["properties"].(map[string]any)
	for _, k := range slices.Sorted(maps.Keys(props)) {
		if val, ok := x[k]; ok {
			if err := checkSchema(path+"."+k, val, props[k]); err != nil {
				return err
			}
		}
	}
	return checkExtras(path, x, props, m)
}

// checkExtras applies additionalProperties to the keys not declared in props: false forbids them, a schema checks each.
func checkExtras(path string, x, props, m map[string]any) error {
	ap, has := m["additionalProperties"]
	if !has {
		return nil
	}
	for _, k := range slices.Sorted(maps.Keys(x)) {
		if _, declared := props[k]; declared {
			continue
		}
		if err := checkSchema(path+"."+k, x[k], ap); err != nil {
			return fmt.Errorf("%s: unexpected key %q: %w", path, k, err)
		}
	}
	return nil
}

// schemaShape rejects a malformed enforced keyword the validator would skip; it recurses into subschemas.
func schemaShape(sch any) error {
	m, ok := sch.(map[string]any)
	if !ok {
		return nil
	}
	if err := keywordShape(m); err != nil {
		return err
	}
	if err := propertiesShape(m); err != nil {
		return err
	}
	if tuple, ok := m["items"].([]any); ok {
		for _, s := range tuple {
			if err := schemaShape(s); err != nil {
				return err
			}
		}
	} else if err := schemaShape(m["items"]); err != nil {
		return err
	}
	if err := schemaShape(m["additionalProperties"]); err != nil {
		return err
	}
	return schemaShape(m["additionalItems"])
}

// propertiesShape rejects a non-object properties keyword and recurses into each property schema.
func propertiesShape(m map[string]any) error {
	props, has := m["properties"]
	if !has {
		return nil
	}
	pm, ok := props.(map[string]any)
	if !ok {
		return errors.New("properties must be an object")
	}
	for _, p := range pm {
		if err := schemaShape(p); err != nil {
			return err
		}
	}
	return nil
}

// keywordShape rejects a malformed required or enum keyword.
func keywordShape(m map[string]any) error {
	if req, has := m["required"]; has {
		names, ok := req.([]any)
		if !ok {
			return errors.New("required must be an array of property names")
		}
		for _, n := range names {
			if _, isStr := n.(string); !isStr {
				return errors.New("required must hold only property names")
			}
		}
	}
	if enum, has := m["enum"]; has {
		if _, ok := enum.([]any); !ok {
			return errors.New("enum must be an array")
		}
	}
	return nil
}

// collectUnchecked adds every keyword in sch (and its properties and items) that checkSchema does not enforce.
func collectUnchecked(sch any, skipped map[string]bool) {
	m, ok := sch.(map[string]any)
	if !ok {
		return
	}
	for k := range m {
		if !schemaKnown[k] && !schemaNotes[k] {
			skipped[k] = true
		}
	}
	props, _ := m["properties"].(map[string]any)
	for _, p := range props {
		collectUnchecked(p, skipped)
	}
	if tuple, ok := m["items"].([]any); ok { // tuple form: every positional schema
		for _, s := range tuple {
			collectUnchecked(s, skipped)
		}
	} else {
		collectUnchecked(m["items"], skipped)
	}
	collectUnchecked(m["additionalItems"], skipped)
	collectUnchecked(m["additionalProperties"], skipped)
}

// typeMatches checks val against a schema "type" given as a name or a list of names.
func typeMatches(val, t any) bool {
	switch tt := t.(type) {
	case string:
		return jsonTypeIs(val, tt)
	case []any:
		for _, n := range tt {
			if s, ok := n.(string); ok && jsonTypeIs(val, s) {
				return true
			}
		}
	}
	return false
}

func jsonTypeName(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case json.Number:
		if r, ok := new(big.Rat).SetString(string(x)); ok && r.IsInt() {
			return "integer"
		}
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	}
	return "object"
}

func jsonTypeIs(v any, t string) bool {
	n := jsonTypeName(v)
	return n == t || (t == "number" && n == "integer")
}

// spanPairs orders the {..} and [..] delimiters so the one whose opener comes first (the outer span) is tried first.
func spanPairs(s string) [][2]string {
	if o, a := strings.Index(s, "{"), strings.Index(s, "["); a >= 0 && (o < 0 || a < o) {
		return [][2]string{{"[", "]"}, {"{", "}"}}
	}
	return [][2]string{{"{", "}"}, {"[", "]"}}
}

// lastFenceJSON is the closing fenced block's body and whether it is valid JSON; none when no fence closes s.
func lastFenceJSON(s string) (string, bool) {
	end := strings.LastIndex(s, "```")
	if end <= 0 {
		return "", false
	}
	start := strings.LastIndex(s[:end], "```")
	if start < 0 {
		return "", false
	}
	body := s[start+3 : end]
	if nl := strings.IndexByte(body, '\n'); nl >= 0 {
		body = body[nl+1:]
	}
	t := strings.TrimSpace(body)
	return t, json.Valid([]byte(t))
}

// balancedTailJSON scans from the last closing delimiter back to find a valid trailing JSON object or array.
func balancedTailJSON(s string, open, closeByte byte) (string, bool) {
	end := strings.LastIndexByte(s, closeByte)
	if end < 0 {
		return "", false
	}
	for i := end; i >= 0; i-- {
		if s[i] == open && json.Valid([]byte(s[i:end+1])) {
			return s[i : end+1], true
		}
	}
	return "", false
}

// jsonSpan is the JSON in an answer: the text itself, a fenced block, or the outermost/trailing {...} / [...] span.
func jsonSpan(answer string) string {
	s := strings.TrimSpace(answer)
	if json.Valid([]byte(s)) {
		return s
	}
	if t, ok := lastFenceJSON(s); ok {
		return t
	}
	for _, p := range spanPairs(s) {
		if i, j := strings.Index(s, p[0]), strings.LastIndex(s, p[1]); i >= 0 && j > i && json.Valid([]byte(s[i:j+1])) {
			return s[i : j+1]
		}
		if t, ok := balancedTailJSON(s, p[0][0], p[1][0]); ok {
			return t
		}
	}
	return s
}

var (
	_ = schemas.Register(schemas.Format{
		Name: "dispatch-events", Owner: "internal/agent/wire", Kind: schemas.Log, Version: EventSchema,
		Glob:  func() string { return filepath.Join(paths.DispatchDir(), "*"+paths.DispatchEventsSuffix) },
		New:   func() any { return new(Event) },
		Clean: "dispatch-log",
	})

	_ = schemas.Register(schemas.Format{
		Name: "ask-envelope", Owner: "internal/agent/wire", Kind: schemas.Wire, Version: EnvelopeSchema,
		New: func() any { return new(Envelope) },
	})

	_ = schemas.Register(schemas.Format{
		Name: "live-request", Owner: "internal/agent/wire", Kind: schemas.Wire, Version: LiveSchema,
		New: func() any { return new(LiveRequest) },
	})
)

// SchemaFor is the JSON Schema of T; API shape after github.com/zendev-sh/goai SchemaFrom (MIT), code written here.
func SchemaFor[T any]() string {
	b, err := json.Marshal(schemaOf(reflect.TypeFor[T](), map[reflect.Type]bool{}))
	if err != nil {
		panic("wire.SchemaFor: " + err.Error()) // only plain maps and strings are marshaled
	}
	return string(b)
}

var (
	timeType = reflect.TypeFor[time.Time]()
	rawType  = reflect.TypeFor[json.RawMessage]()
)

// schemaOf panics on a recursive type: callers are package-level vars, so it surfaces at init.
func schemaOf(t reflect.Type, path map[reflect.Type]bool) map[string]any {
	if t.Name() != "" {
		if path[t] {
			panic("wire.SchemaFor: recursive type " + t.String())
		}
		path[t] = true
		defer delete(path, t)
	}
	if sc := scalarSchema(t); sc != nil {
		return sc
	}
	switch t.Kind() {
	case reflect.Pointer:
		return schemaOf(t.Elem(), path)
	case reflect.Slice, reflect.Array:
		return map[string]any{"type": "array", "items": schemaOf(t.Elem(), path)}
	case reflect.Map:
		return map[string]any{"type": "object", "additionalProperties": schemaOf(t.Elem(), path)}
	case reflect.Struct:
		props, required := map[string]any{}, []string{}
		structFields(t, path, props, &required)
		return map[string]any{"type": "object", "additionalProperties": false, "required": required, "properties": props}
	}
	return map[string]any{}
}

// scalarSchema is the schema of a leaf type (time, bytes, raw JSON included), or nil for a composite.
func scalarSchema(t reflect.Type) map[string]any {
	switch {
	case t == timeType:
		return map[string]any{"type": "string", "format": "date-time"}
	case t == rawType:
		return map[string]any{}
	case t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8:
		return map[string]any{"type": "string"}
	}
	switch t.Kind() {
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return map[string]any{"type": "integer"}
	case reflect.Float32, reflect.Float64:
		return map[string]any{"type": "number"}
	case reflect.String:
		return map[string]any{"type": "string"}
	}
	return nil
}

// structFields follows encoding/json: an untagged embedded struct flattens, a tagged one nests, "-" drops.
func structFields(t reflect.Type, path map[reflect.Type]bool, props map[string]any, required *[]string) {
	for _, f := range reflect.VisibleFields(t) {
		if len(f.Index) > 1 { // promoted fields come through their embedded struct below
			continue
		}
		name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
		ft := f.Type
		if ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		switch {
		case f.Tag.Get("json") == "-":
		case f.Anonymous && name == "" && ft.Kind() == reflect.Struct:
			structFields(ft, path, props, required)
		case f.IsExported():
			props[cmp.Or(name, f.Name)] = fieldSchema(f, path)
			if !strings.Contains(","+opts+",", ",omitempty,") {
				*required = append(*required, cmp.Or(name, f.Name))
			}
		}
	}
}

func fieldSchema(f reflect.StructField, path map[reflect.Type]bool) map[string]any {
	p := schemaOf(f.Type, path)
	for opt := range strings.SplitSeq(f.Tag.Get("jsonschema"), ",") {
		if vals, ok := strings.CutPrefix(opt, "enum="); ok {
			p["enum"] = strings.Split(vals, "|")
		} else if desc, ok := strings.CutPrefix(opt, "description="); ok {
			p["description"] = desc
		}
	}
	return p
}

// SubtreeContract is one component or grouping entry returned by a read-only or contract partition leaf.
type SubtreeContract struct {
	Path        string   `json:"path" jsonschema:"description=repo-relative directory or file path"`
	Summary     string   `json:"summary" jsonschema:"description=one-line role of the package or file"`
	Interface   []string `json:"interface,omitempty" jsonschema:"description=verified [file:symbol] exported API entries"`
	Invariants  []string `json:"invariants,omitempty" jsonschema:"description=verified [file:symbol] invariants"`
	SideEffects []string `json:"side_effects,omitempty" jsonschema:"description=verified [file:symbol] external side effects"`
	KeyFiles    []string `json:"key_files,omitempty" jsonschema:"description=primary source files in this subtree"`
}

// SubtreeIndex is the structured return envelope for a subtree partition leaf (`subtree_index`).
type SubtreeIndex struct {
	SubtreeIndex []SubtreeContract `json:"subtree_index"`
}

// SubtreeIndexSchema returns the JSON Schema for SubtreeIndex, the index a Handback embeds.
func SubtreeIndexSchema() string { return SchemaFor[SubtreeIndex]() }

// Intake is Core directive 2's typed classification of an ask, filled before any edit or dispatch.
type Intake struct {
	Shape       string   `json:"shape" jsonschema:"enum=question|plan|task,description=question or discussion: no edits; plan: plan only"`
	Restated    []string `json:"restated" jsonschema:"description=the ask restated point by point; empty when it was not reworded"`
	Destructive bool     `json:"destructive" jsonschema:"description=deletes, overwrites, reverts, pushes or installs: wait for an explicit yes"`
}

// SurveySource is one web source a survey read, with the finding it supports.
type SurveySource struct {
	URL     string `json:"url" jsonschema:"description=the page read"`
	Finding string `json:"finding" jsonschema:"description=what the page shows that bears on the change"`
}

// Survey is Core directive 1's typed web survey; no sources with Queries set means nothing was found.
type Survey struct {
	Queries []string       `json:"queries" jsonschema:"description=the searches run"`
	Sources []SurveySource `json:"sources" jsonschema:"description=pages read and their findings; empty when nothing was found"`
}

// handbackSchemas is the Handback schema without and with the changes key required.
var handbackSchemas = sync.OnceValue(func() [2]string {
	base := SchemaFor[Handback]()
	var m map[string]any
	if err := json.Unmarshal([]byte(base), &m); err != nil {
		panic("wire.HandbackSchema: " + err.Error())
	}
	req := slices.DeleteFunc(slices.Clone(m["required"].([]any)), func(k any) bool { return k == "changes" })
	var out [2]string
	for i, r := range [][]any{req, append(slices.Clone(req), "changes")} { // only a writing leaf must send changes
		m["required"] = r
		b, err := json.Marshal(m)
		if err != nil {
			panic("wire.HandbackSchema: " + err.Error())
		}
		out[i] = string(b)
	}
	return out
})

// init makes Decode[Handback] check the read schema: changes is required only of a writing leaf.
func init() { decodeSchemas.Store(reflect.TypeFor[Handback](), HandbackSchema(false)) }

// HandbackSchema is the worker-return schema; writes also requires the changes key.
func HandbackSchema(writes bool) string {
	if writes {
		return handbackSchemas()[1]
	}
	return handbackSchemas()[0]
}

// RepairHandback mends string-for-list, missing required list and numeric-string slips (write schema); notes name each.
func RepairHandback(raw string) (string, []string) {
	return RepairHandbackFor(raw, HandbackSchema(true))
}

// RepairHandbackFor repairs raw against the given handback schema (read or write); notes name each change.
func RepairHandbackFor(raw, schema string) (string, []string) {
	v, err := decodeExact(jsonSpan(raw))
	sch, serr := decodeExact(schema)
	if _, isObj := v.(map[string]any); err != nil || serr != nil || !isObj {
		return raw, nil
	}
	var notes []string
	out, err := encodeExact(repairShape("handback", v, sch, &notes))
	if err != nil || len(notes) == 0 {
		return raw, nil
	}
	return out, notes
}

// DecodeHandback repairs then decodes a handback call; an empty summary is invalid; guard and stream share it.
func DecodeHandback(raw string) (Handback, []string, error) {
	fixed, notes := RepairHandback(raw)
	h, _, err := Decode[Handback](fixed)
	if err == nil && strings.TrimSpace(h.Summary) == "" {
		err = errors.New("summary must be a non-empty string")
	}
	return h, notes, err
}

// schemaType is sch's "type" keyword when it is a single name, else "".
func schemaType(sch any) string {
	m, _ := sch.(map[string]any)
	t, _ := m["type"].(string)
	return t
}

// repairShape returns v with the slips RepairHandback names mended against sch; each repair adds a note.
func repairShape(path string, v, sch any, notes *[]string) any {
	m, _ := sch.(map[string]any)
	switch x := v.(type) {
	case map[string]any:
		return repairObject(path, x, m, notes)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = repairShape(path+"[]", e, m["items"], notes)
		}
		return out
	case string:
		return repairString(path, x, m, notes)
	}
	return v
}

// repairObject mends x's required lists and optional nulls, then each declared property.
func repairObject(path string, x, m map[string]any, notes *[]string) any {
	props, _ := m["properties"].(map[string]any)
	out := maps.Clone(x)
	req, _ := m["required"].([]any)
	for _, r := range req {
		if k, _ := r.(string); out[k] == nil && schemaType(props[k]) == "array" {
			out[k] = []any{}
			*notes = append(*notes, path+"."+k+" set to []")
		}
	}
	for _, k := range slices.Sorted(maps.Keys(out)) {
		ps, ok := props[k]
		if !ok {
			if m["additionalProperties"] == false { // Pi's strict validation refuses the key; Go's decode drops it anyway
				delete(out, k)
				*notes = append(*notes, path+"."+k+" unknown key dropped")
			}
			continue
		}
		if out[k] == nil && !slices.Contains(req, any(k)) { // an optional null counts as absent, as in pruneExtras
			delete(out, k)
			*notes = append(*notes, path+"."+k+" null dropped")
			continue
		}
		out[k] = repairShape(path+"."+k, out[k], ps, notes)
	}
	return out
}

// repairString wraps a string the schema wants as a list of strings, and parses one it wants as a number.
func repairString(path, s string, m map[string]any, notes *[]string) any {
	switch schemaType(m) {
	case "array":
		if schemaType(m["items"]) == "string" {
			*notes = append(*notes, path+" wrapped in a list")
			return []any{s}
		}
	case "integer", "number":
		n := strings.TrimSpace(s)
		if i, err := strconv.ParseInt(n, 10, 64); err == nil {
			*notes = append(*notes, path+" read as a number")
			return json.Number(strconv.FormatInt(i, 10)) // normalized: "+1" and "01" are not JSON numerals
		}
		if f, err := strconv.ParseFloat(n, 64); err == nil && schemaType(m) == "number" && !math.IsInf(f, 0) && !math.IsNaN(f) {
			*notes = append(*notes, path+" read as a number")
			return json.Number(strconv.FormatFloat(f, 'g', -1, 64))
		}
	}
	return s
}

// IsHandbackSchema reports whether schema is a HandbackSchema; Pi answers it with its handback tool.
func IsHandbackSchema(schema string) bool {
	c := compactJSON(schema)
	return c == compactJSON(handbackSchemas()[0]) || c == compactJSON(handbackSchemas()[1])
}

// Subtree failure placeholders preserved across fan-in merges when a worker or scout times out or fails.
const (
	SubtreeFailedSummary = "(Documentation failed / Subagent execution timeout)"
	SubtreeScoutPending  = "(Details pending/documentation failed)"
)

// PlaceholderContract builds a typed fallback entry for a timed-out or failed partition worker or scout.
func PlaceholderContract(root string, scout bool) SubtreeContract {
	p := path.Clean(filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(root), "./")))
	if p == "" {
		p = "."
	}
	if scout {
		return SubtreeContract{
			Path: p, Summary: SubtreeFailedSummary,
			Interface: []string{SubtreeScoutPending}, Invariants: []string{SubtreeScoutPending},
			SideEffects: []string{SubtreeScoutPending},
		}
	}
	return SubtreeContract{Path: p, Summary: SubtreeFailedSummary}
}

func isSubtreePlaceholder(s string) bool {
	return s == "" || s == SubtreeFailedSummary || s == SubtreeScoutPending
}

// Merge is x plus more, one entry per cleaned path sorted by path; real data overwrites failure placeholders.
func (x SubtreeIndex) Merge(more ...SubtreeIndex) SubtreeIndex {
	by := map[string]*SubtreeContract{}
	for _, ix := range append([]SubtreeIndex{x}, more...) {
		for _, e := range ix.SubtreeIndex {
			p := path.Clean(filepath.ToSlash(e.Path))
			cur := by[p]
			if cur == nil {
				cur = &SubtreeContract{Path: p}
				by[p] = cur
			}
			cur.Summary = mergeSummary(cur.Summary, e.Summary)
			cur.Interface, cur.Invariants = unionContracts(cur.Interface, e.Interface), unionContracts(cur.Invariants, e.Invariants)
			cur.SideEffects, cur.KeyFiles = unionContracts(cur.SideEffects, e.SideEffects), unionContracts(cur.KeyFiles, e.KeyFiles)
		}
	}
	out := SubtreeIndex{SubtreeIndex: make([]SubtreeContract, 0, len(by))}
	for _, p := range slices.Sorted(maps.Keys(by)) {
		out.SubtreeIndex = append(out.SubtreeIndex, *by[p])
	}
	return out
}

func mergeSummary(cur, next string) string {
	if next == "" || strings.Contains(cur, next) {
		return cur
	}
	if isSubtreePlaceholder(cur) {
		return next
	}
	if isSubtreePlaceholder(next) {
		return cur
	}
	return cur + "; " + next
}

// unionContracts merges a and b in order, dropping failure placeholders once any real entry is present.
func unionContracts(a, b []string) []string {
	out := make([]string, 0, len(a)+len(b))
	hasReal := false
	for _, list := range [][]string{a, b} {
		for _, s := range list {
			if !isSubtreePlaceholder(s) {
				hasReal = true
			}
			if s != "" && !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
	}
	if hasReal {
		out = slices.DeleteFunc(out, isSubtreePlaceholder)
	}
	return out
}

// DecodeSubtreeIndex extracts SubtreeContract items from a SubtreeIndex wrapper or a single SubtreeContract object.
func DecodeSubtreeIndex(answer string) ([]SubtreeContract, []string, error) {
	if idx, notes, err := Decode[SubtreeIndex](answer); err == nil {
		return idx.SubtreeIndex, notes, nil
	}
	one, notes, err := Decode[SubtreeContract](answer)
	if err != nil {
		return nil, nil, err
	}
	return []SubtreeContract{one}, notes, nil
}
