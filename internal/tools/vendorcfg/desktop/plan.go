package desktop

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

type Action string

const (
	Add    Action = "add"
	Change Action = "change"
	Keep   Action = "keep"
	Remove Action = "remove"
)

type Edit struct {
	Name   string `json:"name"`
	Action Action `json:"action"`
}

// ChangePlan owns immutable snapshots; changing caller input or returned edits cannot redirect an apply.
type ChangePlan struct {
	path   string
	edits  []Edit
	before snapshot
	after  []byte
}

func (p ChangePlan) Path() string  { return p.path }
func (p ChangePlan) Edits() []Edit { return slices.Clone(p.edits) }

// String and GoString keep opaque environment bytes out of ordinary diagnostic formatting.
func (p ChangePlan) String() string {
	return fmt.Sprintf("desktop plan: %s (%d edits)", p.path, len(p.edits))
}
func (p ChangePlan) GoString() string { return p.String() }

// Plan treats managed names as the ownership boundary; omitted owned entries are removed, foreign entries survive.
func Plan(path string, desired []capability.MCPServer, managed []string) (ChangePlan, error) {
	path, err := fsx.Canonical(path)
	if err != nil {
		return ChangePlan{}, err
	}
	wanted, names, err := desiredServers(desired, managed)
	if err != nil {
		return ChangePlan{}, err
	}
	before, err := load(path)
	if err != nil {
		return ChangePlan{}, err
	}
	doc, err := decode(before.data)
	if err != nil {
		return ChangePlan{}, err
	}
	p := ChangePlan{path: path, before: before, after: bytes.Clone(before.data)}
	for _, name := range names {
		edit, next, err := planServer(p.after, doc.servers, name, wanted)
		if err != nil {
			return ChangePlan{}, err
		}
		p.edits = append(p.edits, edit)
		p.after = next
	}
	if _, err := decode(p.after); err != nil {
		return ChangePlan{}, err
	}
	return p, nil
}

func desiredServers(desired []capability.MCPServer, managed []string) (map[string]capability.MCPServer, []string, error) {
	owned := map[string]bool{}
	for _, name := range managed {
		if strings.TrimSpace(name) == "" {
			return nil, nil, errors.New("desktop: managed name is empty")
		}
		owned[name] = true
	}
	wanted := map[string]capability.MCPServer{}
	for _, cfg := range desired {
		if !owned[cfg.Name] {
			return nil, nil, errors.New("desktop: desired server is not in managed names")
		}
		if _, duplicate := wanted[cfg.Name]; duplicate {
			return nil, nil, errors.New("desktop: duplicate desired server")
		}
		if cfg.URL != "" || (cfg.Transport != "" && cfg.Transport != "stdio") {
			return nil, nil, errors.New("desktop: only stdio MCP configuration is supported")
		}
		if err := cfg.Validate(); err != nil {
			return nil, nil, errors.New("desktop: desired MCP server requires a command")
		}
		wanted[cfg.Name] = cfg
	}
	return wanted, slices.Sorted(maps.Keys(owned)), nil
}

func planServer(data []byte, current map[string]json.RawMessage, name string, wanted map[string]capability.MCPServer) (Edit, []byte, error) {
	old, exists := current[name]
	cfg, desired := wanted[name]
	edit := Edit{Name: name, Action: Keep}
	if !desired {
		if !exists {
			return edit, data, nil
		}
		edit.Action = Remove
		next, err := vendorcfg.SpliceJSON(data, []string{"mcpServers", name}, vendorcfg.Remove{})
		return edit, next, err
	}
	fields := map[string]json.RawMessage{}
	if exists {
		var err error
		fields, err = object(old)
		if err != nil {
			return edit, nil, err
		}
	}
	next, changed, err := mergeServer(fields, cfg)
	if err != nil || (exists && !changed) {
		return edit, data, err
	}
	edit.Action = Add
	if exists {
		edit.Action = Change
	}
	out, err := vendorcfg.SpliceJSON(data, []string{"mcpServers", name}, next)
	return edit, out, err
}

// Only these three fields are owned even inside a managed entry; vendor extension fields remain opaque.
func mergeServer(fields map[string]json.RawMessage, cfg capability.MCPServer) (map[string]any, bool, error) {
	next := map[string]any{}
	for name, raw := range fields {
		var value any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if err := decoder.Decode(&value); err != nil {
			return nil, false, errors.New("desktop: invalid MCP field")
		}
		next[name] = value
	}
	changed := false
	for name, value := range map[string]any{"command": cfg.Command, "args": cfg.Args, "env": cfg.Env} {
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, false, err
		}
		var normalized any
		if err := json.Unmarshal(encoded, &normalized); err != nil {
			return nil, false, err
		}
		if equivalentField(name, next[name], normalized) {
			continue
		}
		changed = true
		if normalized == nil {
			delete(next, name)
		} else {
			next[name] = normalized
		}
	}
	return next, changed, nil
}

func equivalentField(name string, old, next any) bool {
	if name == "args" && emptyArray(old) && emptyArray(next) {
		return true
	}
	if name == "env" && emptyObject(old) && emptyObject(next) {
		return true
	}
	return reflect.DeepEqual(old, next)
}

func emptyArray(v any) bool {
	array, ok := v.([]any)
	return v == nil || (ok && len(array) == 0)
}

func emptyObject(v any) bool {
	object, ok := v.(map[string]any)
	return v == nil || (ok && len(object) == 0)
}
