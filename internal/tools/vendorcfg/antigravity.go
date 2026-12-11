package vendorcfg

import (
	"maps"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/loss"
)

// NewAntigravity maps Antigravity's mcp_config.json (global or plugin): mcpServers with variables and headers.
func NewAntigravity() Codec {
	return treeCodec{
		name:    "antigravity",
		format:  FormatJSON,
		managed: []string{"mcpServers"},
		decode:  antigravityDecode,
		encode:  antigravityEncode,
	}
}

var antigravityServers = serverShape{decode: antigravityServerDecode, encode: antigravityServerEncode}

func antigravityDecode(tree map[string]any) (Config, []loss.Loss) {
	return Config{
		MCPServers: decodeServers(obj(tree, "mcpServers"), antigravityServers),
	}, nil
}

func antigravityEncode(tree map[string]any, cur, next Config) []loss.Loss {
	var items []loss.Loss
	if !equalish(cur.MCPServers, next.MCPServers) {
		items = putServers(tree, []string{"mcpServers"}, next.MCPServers, antigravityServers)
	}
	items = append(items, dropHooks(next, "antigravity hooks live in ~/.gemini/config/hooks.json")...)
	return append(items, dropUnsupported(next,
		note{"model", "antigravity mcp_config.json carries no model key"},
		note{"effort", "antigravity mcp_config.json carries no reasoning effort"},
		note{"provider", "antigravity mcp_config.json carries no provider key"},
		note{"base_url", "antigravity mcp_config.json carries no base_url"},
		note{"api_key_env", "antigravity mcp_config.json carries no api_key_env"},
		note{"plans_directory", "antigravity mcp_config.json carries no plans directory"},
		note{"env", "antigravity mcp_config.json carries no top-level env block"},
		note{"features", "antigravity mcp_config.json carries no feature table"},
	)...)
}

func antigravityServerDecode(name string, m map[string]any) MCPServer {
	s := MCPServer{
		Name:      name,
		Command:   str(m, "command"),
		Args:      NormalizeStringSlice(stringList(m["args"])),
		Cwd:       str(m, "cwd"),
		URL:       str(m, "url"),
		Headers:   NormalizeStringMap(stringMap(m["headers"])),
		Env:       NormalizeStringMap(stringMap(m["env"])),
		Variables: decodeMCPVariables(m["variables"]),
	}
	s.Transport = inferTransport(s.Command, s.URL)
	if disabled, ok := m["disabled"].(bool); ok && disabled {
		s.Disabled = true
	}
	return s
}

func antigravityServerEncode(_ map[string]any, s MCPServer) (map[string]any, []loss.Loss) {
	// Antigravity plugin mcp_config.json only allows: command, args, env, cwd, url, headers, disabled, variables.
	env, defaults := cleanAntigravityEnv(s.Env)
	headers, hdrDefaults := normalizeMapWithDefaults(s.Headers)
	mergeDefaults(defaults, hdrDefaults)
	args, argDefaults := normalizeSliceWithDefaults(s.Args)
	mergeDefaults(defaults, argDefaults)
	cmd, cmdDefaults := NormalizePlaceholders(s.Command)
	mergeDefaults(defaults, cmdDefaults)
	url, urlDefaults := NormalizePlaceholders(s.URL)
	mergeDefaults(defaults, urlDefaults)

	vars := mergeMCPVariables(s.Variables, collectServerVars(cmd, url, args, env, headers), defaults)
	fields := map[string]any{
		"command":   orNil(cmd),
		"args":      anyList(args),
		"cwd":       orNil(s.Cwd),
		"url":       orNil(url),
		"headers":   anyMap(headers),
		"env":       anyMap(env),
		"variables": encodeMCPVariables(vars),
	}
	if s.Disabled {
		fields["disabled"] = true
	}
	var items []loss.Loss
	if s.Transport == transportSSE {
		items = append(items, serverLoss(s, "transport", loss.Degraded, "antigravity has no legacy SSE transport; use streamable HTTP or npx -y mcp-remote"))
	}
	return merged(nil, fields), items
}

func decodeMCPVariables(v any) []MCPVariable {
	raw, ok := v.([]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	var out []MCPVariable
	for _, it := range raw {
		m, ok := it.(map[string]any)
		if !ok || str(m, "name") == "" {
			continue
		}
		out = append(out, MCPVariable{
			Name:        str(m, "name"),
			Title:       str(m, "title"),
			Description: str(m, "description"),
		})
	}
	return out
}

func encodeMCPVariables(vars []MCPVariable) []any {
	if len(vars) == 0 {
		return nil
	}
	out := make([]any, len(vars))
	for i, v := range vars {
		m := map[string]any{"name": v.Name}
		if v.Title != "" {
			m["title"] = v.Title
		}
		if v.Description != "" {
			m["description"] = v.Description
		}
		out[i] = m
	}
	return out
}

func cleanAntigravityEnv(env map[string]string) (map[string]string, map[string]string) {
	if len(env) == 0 {
		return nil, nil
	}
	out := map[string]string{}
	defaults := map[string]string{}
	for k, v := range env {
		if IsPassthroughEnv(k, v) {
			continue // Antigravity stdio inherits OS env; pass-through entries are redundant.
		}
		norm, d := NormalizePlaceholders(v)
		out[k] = norm
		mergeDefaults(defaults, d)
	}
	if len(out) == 0 {
		return nil, defaults
	}
	return out, defaults
}

func normalizeMapWithDefaults(m map[string]string) (map[string]string, map[string]string) {
	if len(m) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(m))
	defaults := map[string]string{}
	for k, v := range m {
		norm, d := NormalizePlaceholders(v)
		out[k] = norm
		mergeDefaults(defaults, d)
	}
	return out, defaults
}

func normalizeSliceWithDefaults(xs []string) ([]string, map[string]string) {
	if len(xs) == 0 {
		return nil, nil
	}
	out := make([]string, len(xs))
	defaults := map[string]string{}
	for i, s := range xs {
		norm, d := NormalizePlaceholders(s)
		out[i] = norm
		mergeDefaults(defaults, d)
	}
	return out, defaults
}

func mergeDefaults(dst, src map[string]string) {
	maps.Copy(dst, src)
}

func collectServerVars(cmd, url string, args []string, env, headers map[string]string) []string {
	vals := make([]string, 0, 2+len(args)+len(env)+len(headers))
	vals = append(vals, cmd, url)
	vals = append(vals, args...)
	for _, k := range slices.Sorted(maps.Keys(env)) {
		vals = append(vals, env[k])
	}
	for _, k := range slices.Sorted(maps.Keys(headers)) {
		vals = append(vals, headers[k])
	}
	return ExtractVarNames(vals...)
}

func mergeMCPVariables(existing []MCPVariable, names []string, defaults map[string]string) []MCPVariable {
	byName := map[string]MCPVariable{}
	for _, v := range existing {
		if v.Name != "" {
			byName[v.Name] = v
		}
	}
	for _, name := range names {
		if _, ok := byName[name]; ok {
			continue
		}
		desc := "Environment variable " + name
		if def, ok := defaults[name]; ok && def != "" {
			desc += " (default: " + def + ")"
		}
		byName[name] = MCPVariable{
			Name:        name,
			Title:       readableVarTitle(name),
			Description: desc,
		}
	}
	if len(byName) == 0 {
		return nil
	}
	var out []MCPVariable
	for _, k := range slices.Sorted(maps.Keys(byName)) {
		out = append(out, byName[k])
	}
	return out
}

func readableVarTitle(name string) string {
	parts := strings.Split(strings.ToLower(name), "_")
	for i, p := range parts {
		if len(p) > 0 {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, " ")
}
