// Package shared contains codec mechanics, below the public registry to avoid an import cycle.
package shared

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
)

// Object is a JSON object whose unconsumed values can be retained as wire extras.
type Object map[string]json.RawMessage

// Parse rejects null and non-object roots.
func Parse(raw []byte) (Object, error) {
	var o Object
	if err := json.Unmarshal(raw, &o); err != nil {
		return nil, err
	}
	if o == nil {
		return nil, errors.New("expected JSON object")
	}
	return o, nil
}

// Take validates and removes one known field. Missing fields retain the destination's zero value.
func (o Object) Take(key string, dst any) error {
	raw, ok := o[key]
	if !ok {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	o.RetainNested(key, raw, dst)
	delete(o, key)
	return nil
}

// Fields decodes a known field set, returning the first malformed field.
func (o Object) Fields(fields map[string]any) error {
	for key, dst := range fields {
		if err := o.Take(key, dst); err != nil {
			return err
		}
	}
	return nil
}

// Note appends content-free loss metadata.
func Note(rep *loss.Report, wire route.Wire, path string, kind loss.Kind, detail string) {
	item := loss.Loss{Vendor: string(wire), Path: path, Kind: kind, Detail: detail}
	if slices.Contains(rep.Items, item) {
		return
	}
	rep.Items = append(rep.Items, item)
}

// Extras retains wire-qualified values without claiming they are portable.
func (o Object) Extras(wire route.Wire, rep *loss.Report) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(o))
	for key, value := range o {
		out[string(wire)+"."+key] = value
		Note(rep, wire, key, loss.Extra, "retained as a wire-only extra")
	}
	return out
}

// Merge adds only extras belonging to the target wire, never overwriting translated fields.
func Merge(out map[string]any, extra map[string]json.RawMessage, wire route.Wire, rep *loss.Report) {
	for key, value := range extra {
		prefix, name, ok := strings.Cut(key, ".")
		if !ok || prefix != string(wire) {
			Note(rep, wire, key, loss.Dropped, "foreign wire extra")
			continue
		}
		if path, ok := strings.CutPrefix(name, "$nested."); ok {
			Note(rep, wire, path, loss.Dropped, "archived nested field not written")
			continue
		}
		if _, exists := out[name]; !exists {
			out[name] = value
		}
	}
}

// Tagged retains the original bytes with provenance so opaque wire payloads never cross wires silently.
func Tagged(wire route.Wire, raw json.RawMessage) json.RawMessage {
	b, _ := json.Marshal(struct {
		Wire  route.Wire      `json:"wire"`
		Value json.RawMessage `json:"value"`
	}{wire, raw})
	return b
}

// Original returns the raw value only when its provenance matches the target wire.
func Original(raw json.RawMessage, wire route.Wire) json.RawMessage {
	var v struct {
		Wire  route.Wire      `json:"wire"`
		Value json.RawMessage `json:"value"`
	}
	if json.Unmarshal(raw, &v) == nil && v.Wire == wire {
		return v.Value
	}
	return nil
}

// ArgumentText unwraps a JSON string used to retain invalid arguments from a string-based wire.
func ArgumentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "{}"
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	return string(raw)
}

// Arguments retains malformed JSON argument text as a JSON string rather than losing it.
func Arguments(text string) json.RawMessage {
	if json.Valid([]byte(text)) {
		return json.RawMessage(text)
	}
	b, _ := json.Marshal(text)
	return b
}

// ObjectArgs adapts non-object arguments to the object-only function call wires.
func ObjectArgs(raw json.RawMessage, wire route.Wire, rep *loss.Report) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage(`{}`)
	}
	if o, err := Parse(raw); err == nil && o != nil {
		return raw
	}
	Note(rep, wire, "arguments", loss.Degraded, "non-object arguments wrapped in _raw_arguments")
	b, _ := json.Marshal(map[string]string{"_raw_arguments": ArgumentText(raw)})
	return b
}

// Put adds a field when the caller says it is present, preserving explicit zero numeric values.
func Put(o map[string]any, key string, value any, present bool) {
	if present {
		o[key] = value
	}
}

// RawValue returns an untyped nil for foreign data so an omitted block never becomes a JSON null block.
func RawValue(raw json.RawMessage, wire route.Wire) any {
	if value := Original(raw, wire); value != nil {
		return value
	}
	return nil
}
