package vendorcfg

import (
	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
)

// NewClaude maps settings.json/.mcp.json model, plansDirectory, env, mcpServers, hooks; other keys stay the user's.
func NewClaude() Codec {
	return treeCodec{
		name:    "claude",
		format:  FormatJSON,
		managed: []string{"model", "plansDirectory", "env", "mcpServers", "hooks"},
		decode:  claudeDecode,
		encode:  claudeEncode,
	}
}

// claudeServers is the .mcp.json server object: type, command, args, env, url.
var claudeServers = serverShape{decode: claudeServerDecode, encode: claudeServerEncode}

func claudeDecode(tree map[string]any) (Config, []loss.Loss) {
	hooks, items := decodeHookGroups(obj(tree, "hooks"))
	return Config{
		Model:          route.ModelID(str(tree, "model")),
		PlansDirectory: str(tree, "plansDirectory"),
		Env:            stringMap(tree["env"]),
		MCPServers:     decodeServers(obj(tree, "mcpServers"), claudeServers),
		Hooks:          hooks,
	}, items
}

func claudeEncode(tree map[string]any, cur, next Config) []loss.Loss {
	if cur.Model != next.Model {
		putKey(tree, "model", string(next.Model))
	}
	if cur.PlansDirectory != next.PlansDirectory {
		putKey(tree, "plansDirectory", next.PlansDirectory)
	}
	if !equalish(cur.Env, next.Env) {
		putKey(tree, "env", anyMap(next.Env))
	}
	var items []loss.Loss
	if !equalish(cur.MCPServers, next.MCPServers) {
		items = putServers(tree, []string{"mcpServers"}, next.MCPServers, claudeServers)
	}
	if !equalish(cur.Hooks, next.Hooks) {
		putHookGroups(tree, "hooks", next.Hooks)
	}
	return append(items, dropUnsupported(next,
		note{"effort", "claude settings carry no reasoning effort"},
		note{"provider", "claude has no provider key; the endpoint comes from ANTHROPIC_BASE_URL"},
		note{"base_url", "set ANTHROPIC_BASE_URL in env instead"},
		note{"api_key_env", "claude reads its key through apiKeyHelper, not an env name"},
		note{"features", "claude settings have no feature table"},
	)...)
}

func claudeServerDecode(name string, m map[string]any) MCPServer {
	s := MCPServer{
		Name:      name,
		Transport: str(m, "type"),
		Command:   str(m, "command"),
		Args:      stringList(m["args"]),
		Cwd:       str(m, "cwd"),
		URL:       str(m, "url"),
		Headers:   stringMap(m["headers"]),
		Env:       stringMap(m["env"]),
	}
	if s.Transport == "" {
		s.Transport = inferTransport(s.Command, s.URL)
	}
	return s
}

func claudeServerEncode(prev map[string]any, s MCPServer) (map[string]any, []loss.Loss) {
	kind := orNil(s.Transport)
	if _, spelt := prev["type"]; prev != nil && !spelt && s.Transport == inferTransport(s.Command, s.URL) {
		kind = nil // the user left the type implicit and it still reads the same
	}
	m := merged(prev, map[string]any{
		"type":    kind,
		"command": orNil(s.Command),
		"args":    anyList(s.Args),
		"cwd":     orNil(s.Cwd),
		"url":     orNil(s.URL),
		"headers": anyMap(s.Headers),
		"env":     anyMap(s.Env),
	})
	var items []loss.Loss
	if s.Disabled {
		items = append(items, serverLoss(s, "disabled", loss.Dropped, "claude disables servers in its own state, not here"))
	}
	return m, items
}
