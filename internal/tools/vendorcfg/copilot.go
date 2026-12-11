package vendorcfg

import (
	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
)

// NewCopilot returns the codec for copilot's mcp-config.json and settings: mcpServers, model, effortLevel, env.
func NewCopilot() Codec {
	return treeCodec{
		name:    "copilot",
		format:  FormatJSON,
		managed: []string{"model", "effortLevel", "env", "mcpServers"},
		decode:  copilotDecode,
		encode:  copilotEncode,
	}
}

// copilotServers is the mcp-config.json server object; copilot spells stdio "local" and wants a tools list.
var copilotServers = serverShape{decode: copilotServerDecode, encode: copilotServerEncode}

func copilotDecode(tree map[string]any) (Config, []loss.Loss) {
	return Config{
		Model:      route.ModelID(str(tree, "model")),
		Effort:     route.Effort(str(tree, "effortLevel")),
		Env:        stringMap(tree["env"]),
		MCPServers: decodeServers(obj(tree, "mcpServers"), copilotServers),
	}, nil
}

func copilotEncode(tree map[string]any, cur, next Config) []loss.Loss {
	if cur.Model != next.Model {
		putKey(tree, "model", string(next.Model))
	}
	if cur.Effort != next.Effort {
		putKey(tree, "effortLevel", string(next.Effort))
	}
	if !equalish(cur.Env, next.Env) {
		putKey(tree, "env", anyMap(next.Env))
	}
	var items []loss.Loss
	if !equalish(cur.MCPServers, next.MCPServers) {
		items = putServers(tree, []string{"mcpServers"}, next.MCPServers, copilotServers)
	}
	items = append(items, dropHooks(next, "copilot hooks live in ~/.copilot/hooks/*.json")...)
	return append(items, dropUnsupported(next,
		note{"provider", "copilot takes its provider from COPILOT_PROVIDER_* variables"},
		note{"base_url", "copilot takes the endpoint from COPILOT_PROVIDER_BASE_URL"},
		note{"api_key_env", "copilot takes the token from COPILOT_PROVIDER_BEARER_TOKEN"},
		note{"plans_directory", "copilot has no plans directory setting"},
		note{"features", "copilot config has no feature table"},
	)...)
}

func copilotServerDecode(name string, m map[string]any) MCPServer {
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
	switch s.Transport {
	case "local":
		s.Transport = TransportStdio
	case "":
		s.Transport = inferTransport(s.Command, s.URL)
	}
	return s
}

func copilotServerEncode(prev map[string]any, s MCPServer) (map[string]any, []loss.Loss) {
	kind := s.Transport
	if kind == TransportStdio {
		kind = "local"
	}
	m := merged(prev, map[string]any{
		"type":    orNil(kind),
		"command": orNil(s.Command),
		"args":    anyList(s.Args),
		"cwd":     orNil(s.Cwd),
		"url":     orNil(s.URL),
		"headers": anyMap(s.Headers),
		"env":     anyMap(s.Env),
	})
	if _, ok := m["tools"]; !ok {
		m["tools"] = []any{"*"}
	}
	var items []loss.Loss
	if s.Disabled {
		items = append(items, serverLoss(s, "disabled", loss.Dropped, "copilot mcp-config.json has no disable switch"))
	}
	return m, items
}
