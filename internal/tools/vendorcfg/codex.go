package vendorcfg

import (
	"maps"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
)

// NewCodex maps config.toml model, effort, model_provider and its [model_providers.<p>], [mcp_servers.*], [features].
func NewCodex() Codec {
	return treeCodec{
		name:   "codex",
		format: FormatTOML,
		managed: []string{
			"model", "model_reasoning_effort", "model_provider", "model_providers", "mcp_servers", "features",
		},
		decode: codexDecode,
		encode: codexEncode,
	}
}

// codexServers is the [mcp_servers.<name>] table: command, args, env, url, enabled.
var codexServers = serverShape{decode: codexServerDecode, encode: codexServerEncode}

func codexDecode(tree map[string]any) (Config, []loss.Loss) {
	cfg := Config{
		Model:      route.ModelID(str(tree, "model")),
		Effort:     route.Effort(str(tree, "model_reasoning_effort")),
		Provider:   route.ProviderID(str(tree, "model_provider")),
		MCPServers: decodeServers(obj(tree, "mcp_servers"), codexServers),
		Features:   maps.Clone(obj(tree, "features")),
	}
	if p := lookupObject(tree, []string{"model_providers", string(cfg.Provider)}); cfg.Provider != "" && p != nil {
		cfg.BaseURL, cfg.APIKeyEnv = str(p, "base_url"), str(p, "env_key")
	}
	return cfg, nil
}

func codexEncode(tree map[string]any, cur, next Config) []loss.Loss {
	if cur.Model != next.Model {
		putKey(tree, "model", string(next.Model))
	}
	if cur.Effort != next.Effort {
		putKey(tree, "model_reasoning_effort", string(next.Effort))
	}
	if cur.Provider != next.Provider {
		putKey(tree, "model_provider", string(next.Provider))
	}
	items := codexProvider(tree, cur, next)
	if !equalish(cur.MCPServers, next.MCPServers) {
		items = append(items, putServers(tree, []string{"mcp_servers"}, next.MCPServers, codexServers)...)
	}
	if !equalish(cur.Features, next.Features) {
		putKey(tree, "features", maps.Clone(next.Features))
	}
	items = append(items, dropHooks(next, "codex reads hooks from hooks.json, not config.toml")...)
	return append(items, dropUnsupported(next,
		note{"env", "config.toml has no plain env block; the value belongs in the child environment"},
		note{"plans_directory", "codex has no plans directory setting"},
	)...)
}

// codexProvider updates base_url and env_key of the named provider table, leaving other providers alone.
func codexProvider(tree map[string]any, cur, next Config) []loss.Loss {
	if sameEndpoint(cur, next) {
		return nil
	}
	if next.Provider == "" {
		return dropUnsupported(next,
			note{"base_url", "codex keys the endpoint by model_provider, which is not set"},
			note{"api_key_env", "codex keys the token variable by model_provider, which is not set"},
		)
	}
	path := []string{"model_providers", string(next.Provider)}
	prev := lookupObject(tree, path)
	fields := map[string]any{"base_url": orNil(next.BaseURL), "env_key": orNil(next.APIKeyEnv)}
	if prev == nil && (next.BaseURL != "" || next.APIKeyEnv != "") {
		fields["name"] = string(next.Provider)
	}
	if m := merged(prev, fields); len(m) > 0 || prev != nil {
		putPath(tree, path, m)
	}
	return nil
}

func codexServerDecode(name string, m map[string]any) MCPServer {
	s := MCPServer{
		Name:    name,
		Command: str(m, "command"),
		Args:    stringList(m["args"]),
		URL:     str(m, "url"),
		Env:     stringMap(m["env"]),
	}
	s.Transport = inferTransport(s.Command, s.URL)
	if enabled, ok := m["enabled"].(bool); ok && !enabled {
		s.Disabled = true
	}
	return s
}

func codexServerEncode(prev map[string]any, s MCPServer) (map[string]any, []loss.Loss) {
	var enabled any
	if s.Disabled {
		enabled = false
	}
	m := merged(prev, map[string]any{
		"command": orNil(s.Command),
		"args":    anyList(s.Args),
		"url":     orNil(s.URL),
		"env":     anyMap(s.Env),
		"enabled": enabled,
	})
	var items []loss.Loss
	if s.Transport == TransportSSE {
		detail := "codex has no SSE transport; written as a streamable HTTP url"
		items = append(items, serverLoss(s, "transport", loss.Degraded, detail))
	}
	return m, items
}
