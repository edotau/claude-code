package vendorcfg

import (
	"fmt"
	"maps"
	"slices"

	"github.com/edotau/claude-code/internal/core/loss"
)

// serverShape maps one vendor's MCP server object to and from MCPServer.
type serverShape struct {
	decode func(name string, m map[string]any) MCPServer
	encode func(prev map[string]any, s MCPServer) (map[string]any, []loss.Loss)
}

// decodeServers reads an object keyed by server name, in name order.
func decodeServers(section map[string]any, shape serverShape) []MCPServer {
	var out []MCPServer
	for _, name := range slices.Sorted(maps.Keys(section)) {
		if m, ok := section[name].(map[string]any); ok {
			out = append(out, shape.decode(name, m))
		}
	}
	return out
}

// putServers writes servers as an object keyed by name at path; a server that decodes unchanged keeps its object.
func putServers(tree map[string]any, path []string, servers []MCPServer, shape serverShape) []loss.Loss {
	prevAll := lookupObject(tree, path)
	out := map[string]any{}
	var items []loss.Loss
	for _, s := range servers {
		prev, _ := prevAll[s.Name].(map[string]any)
		if prev != nil && equalish(shape.decode(s.Name, prev), s) {
			out[s.Name] = prev
			continue
		}
		m, lost := shape.encode(prev, s)
		out[s.Name] = m
		items = append(items, lost...)
	}
	putPath(tree, path, out)
	return items
}

// lookupObject returns the object at path, or nil.
func lookupObject(tree map[string]any, path []string) map[string]any {
	m := tree
	for _, k := range path {
		if m = obj(m, k); m == nil {
			return nil
		}
	}
	return m
}

// serverLoss reports a server field the vendor cannot hold.
func serverLoss(s MCPServer, field string, kind loss.Kind, detail string) loss.Loss {
	return loss.Loss{Path: "mcp_servers." + s.Name + "." + field, Kind: kind, Detail: detail}
}

// decodeHookGroups reads the claude/gemini shape {event: [{matcher, hooks: [{type, command, timeout}]}]}.
func decodeHookGroups(section map[string]any) (map[string][]HookRule, []loss.Loss) {
	var out map[string][]HookRule
	var items []loss.Loss
	for _, event := range slices.Sorted(maps.Keys(section)) {
		rules, lost, ok := decodeHookEvent(event, section[event])
		items = append(items, lost...)
		if !ok || len(rules) == 0 {
			continue
		}
		if out == nil {
			out = map[string][]HookRule{}
		}
		out[event] = rules
	}
	return out, items
}

// decodeHookEvent flattens one event's groups; ok is false when the value is not a list of groups.
func decodeHookEvent(event string, v any) ([]HookRule, []loss.Loss, bool) {
	groups, ok := v.([]any)
	if !ok {
		return nil, nil, false
	}
	var rules []HookRule
	var items []loss.Loss
	for gi, g := range groups {
		gm, _ := g.(map[string]any)
		hooks, _ := gm["hooks"].([]any)
		for hi, h := range hooks {
			hm, _ := h.(map[string]any)
			if t := str(hm, "type"); (t != "" && t != "command") || str(hm, "command") == "" {
				path := fmt.Sprintf("hooks.%s[%d].hooks[%d]", event, gi, hi)
				items = append(items, loss.Loss{Path: path, Kind: loss.Dropped, Detail: "not a command hook"})
				continue
			}
			rule := HookRule{Matcher: str(gm, "matcher"), Command: str(hm, "command"), Timeout: integer(hm["timeout"])}
			rules = append(rules, rule)
		}
	}
	return rules, items, true
}

// putHookGroups writes grouped hooks; unchanged events and non-list switches under the key keep their values.
func putHookGroups(tree map[string]any, key string, hooks map[string][]HookRule) {
	prev := obj(tree, key)
	out := map[string]any{}
	for k, v := range prev {
		if _, isList := v.([]any); !isList {
			out[k] = v
		}
	}
	for event, rules := range hooks {
		if len(rules) == 0 {
			continue
		}
		if old, _, ok := decodeHookEvent(event, prev[event]); ok && equalish(old, rules) {
			out[event] = prev[event]
			continue
		}
		out[event] = encodeHookEvent(rules)
	}
	putKey(tree, key, out)
}

// encodeHookEvent groups consecutive rules with the same matcher.
func encodeHookEvent(rules []HookRule) []any {
	var groups []any
	var hooks []any
	for i, r := range rules {
		h := map[string]any{"type": "command", "command": r.Command}
		if r.Timeout > 0 {
			h["timeout"] = r.Timeout
		}
		hooks = append(hooks, h)
		if i+1 < len(rules) && rules[i+1].Matcher == r.Matcher {
			continue
		}
		g := map[string]any{"hooks": hooks}
		if r.Matcher != "" {
			g["matcher"] = r.Matcher
		}
		groups = append(groups, g)
		hooks = nil
	}
	return groups
}

// dropHooks reports each hook event a vendor file cannot hold.
func dropHooks(cfg Config, detail string) []loss.Loss {
	var items []loss.Loss
	for _, event := range slices.Sorted(maps.Keys(cfg.Hooks)) {
		items = append(items, loss.Loss{Path: "hooks." + event, Kind: loss.Dropped, Detail: detail})
	}
	return items
}

// mcpOnlyCodec maps a file whose only managed key holds MCP servers; label and hooksNote word what it cannot carry.
func mcpOnlyCodec(name string, format string, key, label, hooksNote string, shape serverShape) Codec {
	return treeCodec{
		name: name, format: format, managed: []string{key},
		decode: func(tree map[string]any) (Config, []loss.Loss) {
			return Config{MCPServers: decodeServers(obj(tree, key), shape)}, nil
		},
		encode: func(tree map[string]any, cur, next Config) []loss.Loss {
			var items []loss.Loss
			if !equalish(cur.MCPServers, next.MCPServers) {
				items = putServers(tree, []string{key}, next.MCPServers, shape)
			}
			items = append(items, dropHooks(next, hooksNote)...)
			return append(items, dropUnsupported(next,
				note{"model", label + " carries no model key"},
				note{"effort", label + " carries no reasoning effort"},
				note{"provider", label + " carries no provider key"},
				note{"base_url", label + " carries no base_url"},
				note{"api_key_env", label + " carries no api_key_env"},
				note{"plans_directory", label + " carries no plans directory"},
				note{"env", label + " carries no top-level env block"},
				note{"features", label + " carries no feature table"},
			)...)
		},
	}
}

// envServerDecode reads a server entry whose values use ${env:VAR} placeholders.
func envServerDecode(name string, m map[string]any) MCPServer {
	url, _ := NormalizePlaceholders(str(m, "url"))
	s := MCPServer{
		Name:      name,
		Transport: str(m, "type"),
		Command:   str(m, "command"),
		Args:      NormalizeStringSlice(stringList(m["args"])),
		Cwd:       str(m, "cwd"),
		URL:       url,
		Headers:   NormalizeStringMap(stringMap(m["headers"])),
		Env:       NormalizeStringMap(stringMap(m["env"])),
	}
	if s.Transport == "" {
		s.Transport = inferTransport(s.Command, s.URL)
	}
	return s
}
