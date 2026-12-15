package vendorcfg

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
)

// Codec converts one vendor's config document to and from Config.
type Codec interface {
	// Name is the vendor: claude, codex, copilot, gemini, opencode or pi.
	Name() string
	// Format is FormatJSON, FormatJSONC, FormatTOML or FormatYAML.
	Format() string
	// Decode reads the document; vendor-only top-level keys land in Config.Extra.
	Decode(raw []byte) (Config, loss.Report, error)
	// Encode splices cfg into existing, keeping unknown keys and formatting; unchanged sections keep their bytes.
	Encode(cfg Config, existing []byte) ([]byte, loss.Report, error)
}

// treeCodec is the shared engine: each vendor supplies the mapping between its tree and Config.
type treeCodec struct {
	name   string
	format string
	// managed lists the top-level keys the codec maps; every other key is Extra.
	managed []string
	decode  func(tree map[string]any) (Config, []loss.Loss)
	// encode edits tree only for sections where cur != next.
	encode func(tree map[string]any, cur, next Config) []loss.Loss
}

func (c treeCodec) Name() string   { return c.name }
func (c treeCodec) Format() string { return c.format }

// Decode parses raw and maps it to Config, reporting each vendor-only key kept under Extra.
func (c treeCodec) Decode(raw []byte) (Config, loss.Report, error) {
	tree, err := ParseTree(c.format, raw)
	if err != nil {
		return Config{}, loss.Report{}, fmt.Errorf("vendorcfg: %s: %w", c.name, err)
	}
	cfg, items := c.decode(tree)
	cfg.Schema, cfg.Agent = Schema, route.AgentID(c.name)
	sortServers(cfg.MCPServers)
	for _, k := range slices.Sorted(maps.Keys(tree)) {
		if slices.Contains(c.managed, k) {
			continue
		}
		if cfg.Extra == nil {
			cfg.Extra = map[string]any{}
		}
		cfg.Extra[k] = tree[k]
		items = append(items, loss.Loss{Path: k, Kind: loss.Extra, Detail: "vendor-only key kept under extra"})
	}
	return cfg, c.report(items), nil
}

// Encode decodes existing, rewrites only the sections cfg changes and splices the result into existing.
func (c treeCodec) Encode(cfg Config, existing []byte) ([]byte, loss.Report, error) {
	tree, err := ParseTree(c.format, existing)
	if err != nil {
		return nil, loss.Report{}, fmt.Errorf("vendorcfg: %s: %w", c.name, err)
	}
	cur, _ := c.decode(tree)
	next := cfg
	next.MCPServers = slices.Clone(cfg.MCPServers)
	sortServers(cur.MCPServers)
	sortServers(next.MCPServers)
	items := c.encode(tree, cur, next)
	items = append(items, c.applyExtra(tree, cfg)...)
	out, spliced, err := SpliceTree(c.format, existing, tree)
	if err != nil {
		return nil, loss.Report{}, fmt.Errorf("vendorcfg: %s: %w", c.name, err)
	}
	return out, c.report(append(items, spliced.Items...)), nil
}

// applyExtra writes Extra back only to the vendor it came from; for any other vendor each key is dropped.
func (c treeCodec) applyExtra(tree map[string]any, cfg Config) []loss.Loss {
	var items []loss.Loss
	for _, k := range slices.Sorted(maps.Keys(cfg.Extra)) {
		switch {
		case cfg.Agent != "" && string(cfg.Agent) != c.name:
			detail := "key only " + string(cfg.Agent) + " reads"
			items = append(items, loss.Loss{Path: "extra." + k, Kind: loss.Dropped, Detail: detail})
		case slices.Contains(c.managed, k):
			items = append(items, loss.Loss{Path: "extra." + k, Kind: loss.Dropped, Detail: "managed key; the typed field wins"})
		case !same(tree[k], cfg.Extra[k]):
			tree[k] = cfg.Extra[k]
		}
	}
	return items
}

// report stamps the vendor on every item.
func (c treeCodec) report(items []loss.Loss) loss.Report {
	for i := range items {
		items[i].Vendor = c.name
	}
	return loss.Report{Items: items}
}

// sortServers orders servers by name so map-shaped vendor sections compare and encode deterministically.
func sortServers(servers []MCPServer) {
	slices.SortStableFunc(servers, func(a, b MCPServer) int { return strings.Compare(a.Name, b.Name) })
}

// note pairs a Config field with why the vendor cannot hold it.
type note struct {
	field  string
	detail string
}

// dropUnsupported reports each listed field that cfg sets but the vendor file has no place for.
func dropUnsupported(cfg Config, notes ...note) []loss.Loss {
	var items []loss.Loss
	for _, n := range notes {
		if fieldSet(cfg, n.field) {
			items = append(items, loss.Loss{Path: n.field, Kind: loss.Dropped, Detail: n.detail})
		}
	}
	return items
}

// fieldSet reports whether the named Config field holds a value.
func fieldSet(cfg Config, field string) bool {
	check, ok := fieldChecks[field]
	return ok && check(cfg)
}

// fieldChecks maps each droppable field name to its presence test.
var fieldChecks = map[string]func(Config) bool{
	"model":           func(c Config) bool { return c.Model != "" },
	"effort":          func(c Config) bool { return c.Effort != "" },
	"provider":        func(c Config) bool { return c.Provider != "" },
	"base_url":        func(c Config) bool { return c.BaseURL != "" },
	"api_key_env":     func(c Config) bool { return c.APIKeyEnv != "" },
	"plans_directory": func(c Config) bool { return c.PlansDirectory != "" },
	"env":             func(c Config) bool { return len(c.Env) > 0 },
	"mcp_servers":     func(c Config) bool { return len(c.MCPServers) > 0 },
	"hooks":           func(c Config) bool { return len(c.Hooks) > 0 },
	"features":        func(c Config) bool { return len(c.Features) > 0 },
}

// equalish compares two values treating nil and empty slices or maps as equal.
func equalish(a, b any) bool {
	if empty(a) && empty(b) {
		return true
	}
	return same(a, b)
}

// empty reports nil or a zero-length slice, map or string.
func empty(v any) bool {
	if v == nil {
		return true
	}
	r := reflect.ValueOf(v)
	switch r.Kind() {
	case reflect.Slice, reflect.Map, reflect.String:
		return r.Len() == 0
	}
	return false
}

// putKey sets tree[key] to v, or deletes the key when v is nil or empty.
func putKey(tree map[string]any, key string, v any) {
	if empty(v) {
		delete(tree, key)
		return
	}
	tree[key] = v
}

// putPath sets the value at path, creating objects; a nil or empty value deletes it and prunes emptied parents.
func putPath(tree map[string]any, path []string, v any) {
	if len(path) == 1 {
		putKey(tree, path[0], v)
		return
	}
	sub, _ := tree[path[0]].(map[string]any)
	if sub == nil {
		if empty(v) {
			return
		}
		sub = map[string]any{}
	}
	sub = maps.Clone(sub)
	putPath(sub, path[1:], v)
	putKey(tree, path[0], sub)
}

// merged returns a copy of prev with fields applied: a nil or empty field value deletes that key.
func merged(prev any, fields map[string]any) map[string]any {
	out := map[string]any{}
	if m, ok := prev.(map[string]any); ok && m != nil {
		out = maps.Clone(m)
	}
	for k, v := range fields {
		putKey(out, k, v)
	}
	return out
}

// str returns a string field of an object, or "".
func str(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// obj returns an object field, or nil.
func obj(m map[string]any, key string) map[string]any {
	o, _ := m[key].(map[string]any)
	return o
}

// stringList returns a list of strings from a decoded or Go-built list, skipping non-string items.
func stringList(v any) []string {
	if items, ok := v.([]string); ok {
		return slices.Clone(items)
	}
	var out []string
	if items, ok := v.([]any); ok {
		for _, it := range items {
			if s, ok := it.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

// stringMap returns an object of scalars as strings.
func stringMap(v any) map[string]string {
	m, ok := v.(map[string]any)
	if !ok || len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, val := range m {
		if s, ok := val.(string); ok {
			out[k] = s
		} else {
			out[k] = fmt.Sprint(val)
		}
	}
	return out
}

// integer reads a JSON, TOML or YAML number as an int, or 0.
func integer(v any) int {
	switch n := v.(type) {
	case json.Number:
		i, err := strconv.Atoi(n.String())
		if err != nil {
			f, _ := n.Float64()
			return int(f)
		}
		return i
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	}
	return 0
}

// anyList converts strings to a generic list, or nil when empty.
func anyList(items []string) []any {
	if len(items) == 0 {
		return nil
	}
	out := make([]any, len(items))
	for i, s := range items {
		out[i] = s
	}
	return out
}

// anyMap converts a string map to a generic object, or nil when empty.
func anyMap(m map[string]string) map[string]any {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// orNil returns nil for "", so merged deletes the key instead of writing an empty string.
func orNil(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// keyValue keeps the old token field when it already names env (or env is empty), else writes form, or nil.
func keyValue(prev map[string]any, field string, parse func(string) string, form, env string) any {
	old := str(prev, field)
	if parse(old) == env {
		return orNil(old)
	}
	if env == "" {
		return nil
	}
	return fmt.Sprintf(form, env)
}

// sameEndpoint reports equal provider, base URL and token variable.
func sameEndpoint(a, b Config) bool {
	return a.Provider == b.Provider && a.BaseURL == b.BaseURL && a.APIKeyEnv == b.APIKeyEnv
}

// inferTransport names the transport of a server entry that does not spell it.
func inferTransport(command, url string) string {
	switch {
	case command != "":
		return transportStdio
	case url != "":
		return transportHTTP
	}
	return ""
}
