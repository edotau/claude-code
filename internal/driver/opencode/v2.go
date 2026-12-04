package opencode

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/cli/ui/theme"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
)

var (
	opencodeMajorMu   sync.Mutex
	opencodeMajorMemo = map[string]int{}
)

// opencodeVersion is the installed binary and its major through the shared version cache; an empty probe is an error.
func opencodeVersion() (bin string, major int, err error) {
	bin, err = paths.AgentBin("opencode")
	if err != nil {
		return "", 1, nil // no binary keeps V1's offline paths (auth.json inspection)
	}
	major, err = opencodeVersionAt(bin)
	return bin, major, err
}

// opencodeVersionAt is bin's major version (2 for 2.x, else 1), memoized per BinKey; an empty probe is an error.
func opencodeVersionAt(bin string) (int, error) {
	key, ok := paths.BinKey(bin)
	if !ok {
		key = bin
	}
	opencodeMajorMu.Lock()
	major, hit := opencodeMajorMemo[key]
	opencodeMajorMu.Unlock()
	if hit {
		return major, nil
	}
	v := agent.CLIVersionAt(context.Background(), bin)
	if v == "" {
		return 0, fmt.Errorf("opencode: version probe of %s gave no answer in 5s", bin)
	}
	major = 1
	if strings.HasPrefix(v, "2.") {
		major = 2
	}
	opencodeMajorMu.Lock()
	opencodeMajorMemo[key] = major
	opencodeMajorMu.Unlock()
	return major, nil
}

// opencodeIsV2 reports whether the installed opencode is 2.x; a missing or unreadable binary counts as 1.x.
func opencodeIsV2() bool {
	_, major, err := opencodeVersion()
	return err == nil && major == 2
}

func init() {
	agentconfig.OpencodeV2 = opencodeIsV2
	theme.OpencodeV2 = opencodeIsV2
}

// v2Actions renames V1 permission tools to the V2 action names; others keep their name.
var v2Actions = map[string]string{"bash": "shell", "task": "subagent"}

// v2Config rewrites the V1-shaped keys of cfg into opencode 2's native shape; native keys pass through (idempotent).
func v2Config(cfg map[string]any) {
	if p, ok := cfg["provider"].(map[string]any); ok {
		providers, _ := cfg["providers"].(map[string]any)
		cfg["providers"] = mergeMaps(providers, v2Providers(p))
		delete(cfg, "provider")
	}
	if p, ok := cfg["permission"]; ok {
		// a V1 key set after a conversion replaces the earlier rules, as the V1 key did
		cfg["permissions"] = v2Permissions(p)
		delete(cfg, "permission")
	}
	if a, ok := cfg["agent"].(map[string]any); ok {
		agents, _ := cfg["agents"].(map[string]any)
		cfg["agents"] = mergeMaps(agents, v2Agents(a))
		delete(cfg, "agent")
	}
	if m, ok := cfg["mcp"].(map[string]any); ok {
		cfg["mcp"] = v2MCP(m)
	}
	if c, ok := cfg["command"]; ok {
		cfg["commands"] = c
		delete(cfg, "command")
	}
	if sm, ok := cfg["small_model"].(string); ok && sm != "" {
		agents, _ := cfg["agents"].(map[string]any)
		cfg["agents"] = mergeMaps(map[string]any{"title": map[string]any{"model": sm}}, agents)
		delete(cfg, "small_model")
	}
	if s, ok := cfg["skills"].(map[string]any); ok {
		if paths, ok := s["paths"]; ok {
			cfg["skills"] = paths
		} else {
			delete(cfg, "skills")
		}
	}
}

// mergeMaps merges src into dst recursively: a field src supplies wins, a nested map merges, a dst-only field stays.
func mergeMaps(dst, src map[string]any) map[string]any {
	if dst == nil {
		return src
	}
	for k, v := range src {
		if sm, ok := v.(map[string]any); ok {
			if dm, ok := dst[k].(map[string]any); ok {
				dst[k] = mergeMaps(dm, sm)
				continue
			}
		}
		dst[k] = v
	}
	return dst
}

// v2Providers maps each V1 provider to {package: "aisdk:<npm>", settings, headers, models}.
func v2Providers(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for id, raw := range in {
		p, _ := raw.(map[string]any)
		n, legacy := map[string]any{}, map[string]any{}
		for k, v := range p {
			switch k {
			case "npm":
				npm, _ := v.(string)
				legacy["package"] = "aisdk:" + npm
			case "options":
				settings, headers := splitOptions(v)
				legacy["settings"] = settings
				if headers != nil {
					legacy["headers"] = headers
				}
			case "models":
				n[k] = v2Models(v)
			default:
				n[k] = v
			}
		}
		for k, v := range legacy { // converted V1 keys fill only what no native key set
			if _, native := n[k]; !native {
				n[k] = v
			}
		}
		out[id] = n
	}
	return out
}

// splitOptions separates a V1 options block into V2 settings and the headers map.
func splitOptions(v any) (settings, headers map[string]any) {
	o, _ := v.(map[string]any)
	settings = map[string]any{}
	for k, val := range o {
		if k == "headers" {
			headers, _ = val.(map[string]any)
			continue
		}
		settings[k] = val
	}
	return settings, headers
}

// v2Models renames each model's V1 `options` to V2 `settings`.
func v2Models(v any) any {
	in, ok := v.(map[string]any)
	if !ok {
		return v
	}
	out := make(map[string]any, len(in))
	for id, raw := range in {
		m, ok := raw.(map[string]any)
		if !ok {
			out[id] = raw
			continue
		}
		n := make(map[string]any, len(m))
		for k, val := range m {
			if k != "options" {
				n[k] = val
			}
		}
		if opts, has := m["options"]; has {
			if _, native := m["settings"]; !native { // native settings win over V1 options
				n["settings"] = opts
			}
		}
		out[id] = n
	}
	return out
}

// v2Permissions turns a V1 permission value (string or tool map) into V2's ordered {action,resource,effect} rules.
func v2Permissions(v any) []any {
	rule := func(action, resource string, effect any) any {
		if a, ok := v2Actions[action]; ok {
			action = a
		}
		return map[string]any{"action": action, "resource": resource, "effect": effect}
	}
	switch p := v.(type) {
	case string:
		return []any{rule("*", "*", p)}
	case map[string]any:
		rules := []any{}
		for _, action := range sortedKeys(p) {
			if pats, ok := p[action].(map[string]any); ok {
				for _, pat := range sortedKeys(pats) {
					rules = append(rules, rule(action, pat, pats[pat]))
				}
				continue
			}
			rules = append(rules, rule(action, "*", p[action]))
		}
		return rules
	}
	return []any{}
}

// sortedKeys is m's keys with "*" first, so a catch-all rule precedes the specific ones that follow it.
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if (keys[i] == "*") != (keys[j] == "*") {
			return keys[i] == "*"
		}
		return keys[i] < keys[j]
	})
	return keys
}

// v2AgentKeys are the agent keys V2's schema accepts (additionalProperties is false there).
var v2AgentKeys = []string{"model", "request", "system", "description", "mode", "hidden", "color", "steps", "disabled", "permissions"}

// v2Agents maps V1 agents: prompt→system, permission→permissions, disable→disabled; unknown keys drop.
func v2Agents(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for name, raw := range in {
		a, _ := raw.(map[string]any)
		n := map[string]any{}
		for k, v := range a {
			switch {
			case k == "prompt":
				if _, has := a["system"]; !has {
					n["system"] = v
				}
			case k == "permission":
				if _, has := a["permissions"]; !has {
					n["permissions"] = v2Permissions(v)
				}
			case k == "disable":
				if _, has := a["disabled"]; !has {
					n["disabled"] = v
				}
			case slices.Contains(v2AgentKeys, k):
				n[k] = v
			}
		}
		out[name] = n
	}
	return out
}

// v2MCP moves V1 top-level server entries under `servers`, turning `enabled:false` into `disabled:true`.
func v2MCP(m map[string]any) map[string]any {
	servers, _ := m["servers"].(map[string]any)
	if !allObjects(servers) {
		servers = nil // a V1 server definition named "servers", not the V2 container
	}
	native := servers != nil // fixed before the loop: map order must not decide what "servers" is
	out := map[string]any{}
	for name, raw := range m {
		e, ok := raw.(map[string]any)
		if !ok || (name == "servers" && native) {
			out[name] = raw // scalars (timeout) are settings; the container is rebuilt below
			continue
		}
		if servers == nil {
			servers = map[string]any{}
		}
		servers[name] = v2Server(e)
	}
	if servers != nil {
		out["servers"] = servers
	}
	return out
}

// v2Server copies a server entry, turning V1 `enabled` into `disabled` unless a native `disabled` is set.
func v2Server(e map[string]any) map[string]any {
	n := make(map[string]any, len(e))
	for k, v := range e {
		if k == "enabled" {
			if _, has := e["disabled"]; has {
				continue
			}
			k, v = "disabled", v == false
		}
		n[k] = v
	}
	return n
}

// allObjects is true when every value in m is an object (a V2 servers container; a V1 server holds scalars).
func allObjects(m map[string]any) bool {
	for _, v := range m {
		if _, ok := v.(map[string]any); !ok {
			return false
		}
	}
	return true
}
