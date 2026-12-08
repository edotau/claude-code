package vendorcfg

import "github.com/edotau/claude-code/internal/core/loss"

// NewClaudeDesktop maps claude_desktop_config.json: mcpServers only, leaving desktop preferences untouched.
func NewClaudeDesktop() Codec {
	return treeCodec{
		name:    "claude-desktop",
		format:  FormatJSON,
		managed: []string{"mcpServers"},
		decode:  desktopDecode,
		encode:  desktopEncode,
	}
}

var desktopServers = serverShape{decode: desktopServerDecode, encode: desktopServerEncode}

func desktopDecode(tree map[string]any) (Config, []loss.Loss) {
	return Config{
		MCPServers: decodeServers(obj(tree, "mcpServers"), desktopServers),
	}, nil
}

func desktopEncode(tree map[string]any, cur, next Config) []loss.Loss {
	var items []loss.Loss
	if !equalish(cur.MCPServers, next.MCPServers) {
		items = putServers(tree, []string{"mcpServers"}, next.MCPServers, desktopServers)
	}
	items = append(items, dropHooks(next, "claude desktop config carries no hooks")...)
	return append(items, dropUnsupported(next,
		note{"model", "claude desktop config carries no model key"},
		note{"effort", "claude desktop config carries no reasoning effort"},
		note{"provider", "claude desktop config carries no provider key"},
		note{"base_url", "claude desktop config carries no base_url"},
		note{"api_key_env", "claude desktop config carries no api_key_env"},
		note{"plans_directory", "claude desktop config carries no plans directory"},
		note{"env", "claude desktop config carries no top-level env block"},
		note{"features", "claude desktop config carries no feature table"},
	)...)
}

func desktopServerDecode(name string, m map[string]any) MCPServer {
	s := MCPServer{
		Name:    name,
		Command: str(m, "command"),
		Args:    stringList(m["args"]),
		Cwd:     str(m, "cwd"),
		URL:     str(m, "url"),
		Headers: stringMap(m["headers"]),
		Env:     stringMap(m["env"]),
	}
	s.Transport = inferTransport(s.Command, s.URL)
	return s
}

func desktopServerEncode(prev map[string]any, s MCPServer) (map[string]any, []loss.Loss) {
	m := merged(prev, map[string]any{
		"command": orNil(s.Command),
		"args":    anyList(s.Args),
		"cwd":     orNil(s.Cwd),
		"url":     orNil(s.URL),
		"headers": anyMap(s.Headers),
		"env":     anyMap(s.Env),
	})
	var items []loss.Loss
	if s.Disabled {
		items = append(items, serverLoss(s, "disabled", loss.Dropped, "claude desktop has no per-server disabled field"))
	}
	return m, items
}
