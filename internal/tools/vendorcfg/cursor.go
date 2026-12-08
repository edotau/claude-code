package vendorcfg

import "github.com/edotau/claude-code/internal/core/loss"

// NewCursor maps Cursor's mcp.json: mcpServers with ${env:VAR} placeholder syntax.
func NewCursor() Codec {
	return treeCodec{
		name:    "cursor",
		format:  FormatJSON,
		managed: []string{"mcpServers"},
		decode:  cursorDecode,
		encode:  cursorEncode,
	}
}

var cursorServers = serverShape{decode: cursorServerDecode, encode: cursorServerEncode}

func cursorDecode(tree map[string]any) (Config, []loss.Loss) {
	return Config{
		MCPServers: decodeServers(obj(tree, "mcpServers"), cursorServers),
	}, nil
}

func cursorEncode(tree map[string]any, cur, next Config) []loss.Loss {
	var items []loss.Loss
	if !equalish(cur.MCPServers, next.MCPServers) {
		items = putServers(tree, []string{"mcpServers"}, next.MCPServers, cursorServers)
	}
	items = append(items, dropHooks(next, "cursor mcp.json carries no hooks")...)
	return append(items, dropUnsupported(next,
		note{"model", "cursor mcp.json carries no model key"},
		note{"effort", "cursor mcp.json carries no reasoning effort"},
		note{"provider", "cursor mcp.json carries no provider key"},
		note{"base_url", "cursor mcp.json carries no base_url"},
		note{"api_key_env", "cursor mcp.json carries no api_key_env"},
		note{"plans_directory", "cursor mcp.json carries no plans directory"},
		note{"env", "cursor mcp.json carries no top-level env block"},
		note{"features", "cursor mcp.json carries no feature table"},
	)...)
}

func cursorServerDecode(name string, m map[string]any) MCPServer {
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

func cursorServerEncode(prev map[string]any, s MCPServer) (map[string]any, []loss.Loss) {
	m := merged(prev, map[string]any{
		"command": orNil(s.Command),
		"args":    anyList(FormatStringSlice(s.Args, "${env:%s}")),
		"cwd":     orNil(s.Cwd),
		"url":     orNil(FormatPlaceholders(s.URL, "${env:%s}")),
		"headers": anyMap(FormatStringMap(s.Headers, "${env:%s}")),
		"env":     anyMap(FormatStringMap(s.Env, "${env:%s}")),
	})
	var items []loss.Loss
	if s.Disabled {
		items = append(items, serverLoss(s, "disabled", loss.Dropped, "cursor mcp.json has no disable switch"))
	}
	return m, items
}
