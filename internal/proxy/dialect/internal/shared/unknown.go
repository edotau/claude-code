package shared

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
)

type retained struct {
	Wire    route.Wire                 `json:"wire"`
	Value   json.RawMessage            `json:"value"`
	Unknown map[string]json.RawMessage `json:"unknown,omitempty"`
}

// Capture preserves a wire object and identifies opaque fields without inspecting arbitrary schemas or arguments.
func Capture(wire route.Wire, raw json.RawMessage, shape any) json.RawMessage {
	unknown := map[string]json.RawMessage{}
	inspect(raw, reflect.TypeOf(shape), "", unknown)
	b, _ := json.Marshal(retained{Wire: wire, Value: raw, Unknown: unknown})
	return b
}

func inspect(raw json.RawMessage, t reflect.Type, path string, out map[string]json.RawMessage) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == reflect.TypeFor[json.RawMessage]() {
		return
	}
	switch t.Kind() {
	case reflect.Struct:
		inspectObject(raw, t, path, out)
	case reflect.Slice, reflect.Array:
		var values []json.RawMessage
		if json.Unmarshal(raw, &values) != nil {
			return
		}
		for i, value := range values {
			inspect(value, t.Elem(), fmt.Sprintf("%s[%d]", path, i), out)
		}
	}
}

func inspectObject(raw json.RawMessage, t reflect.Type, path string, out map[string]json.RawMessage) {
	o, err := Parse(raw)
	if err != nil {
		return
	}
	known := map[string]reflect.Type{}
	for field := range t.Fields() {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "" {
			name = field.Name
		}
		known[name] = field.Type
	}
	for key, value := range o {
		next := path + "." + key
		if field, ok := known[key]; ok {
			inspect(value, field, next, out)
		} else {
			out[next] = value
		}
	}
}

// RawLosses reports only opaque fields, not copies of already represented fields in Raw.
func RawLosses(raw json.RawMessage, wire route.Wire, path string, rep *loss.Report) {
	var v retained
	if json.Unmarshal(raw, &v) != nil || v.Wire == wire {
		return
	}
	for key := range v.Unknown {
		Note(rep, wire, path+key, loss.Dropped, "opaque source field has no target representation")
	}
}

// RetainNested archives fields outside a typed field's known schema without injecting them into another wire.
func (o Object) RetainNested(key string, raw json.RawMessage, shape any) {
	unknown := map[string]json.RawMessage{}
	inspect(raw, reflect.TypeOf(shape), "", unknown)
	for path, value := range unknown {
		o["$nested."+key+path] = value
	}
}
