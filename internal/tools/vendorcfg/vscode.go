package vendorcfg

import "github.com/edotau/claude-code/internal/core/loss"

// NewVSCode maps .vscode/mcp.json: top-level "servers" with type (stdio|http|sse) and ${env:VAR} placeholders.
func NewVSCode() Codec {
	return treeCodec{
		name:    "vscode",
		format:  FormatJSONC,
		managed: []string{"servers"},
		decode:  vscodeDecode,
		encode:  vscodeEncode,
	}
}

var vscodeServers = serverShape{decode: vscodeServerDecode, encode: vscodeServerEncode}

func vscodeDecode(tree map[string]any) (Config, []loss.Loss) {
	return Config{
		MCPServers: decodeServers(obj(tree, "servers"), vscodeServers),
	}, nil
}

func vscodeEncode(tree map[string]any, cur, next Config) []loss.Loss {
	var items []loss.Loss
	if !equalish(cur.MCPServers, next.MCPServers) {
		items = putServers(tree, []string{"servers"}, next.MCPServers, vscodeServers)
	}
	items = append(items, dropHooks(next, "vscode mcp.json carries no hooks")...)
	return append(items, dropUnsupported(next,
		note{"model", "vscode mcp.json carries no model key"},
		note{"effort", "vscode mcp.json carries no reasoning effort"},
		note{"provider", "vscode mcp.json carries no provider key"},
		note{"base_url", "vscode mcp.json carries no base_url"},
		note{"api_key_env", "vscode mcp.json carries no api_key_env"},
		note{"plans_directory", "vscode mcp.json carries no plans directory"},
		note{"env", "vscode mcp.json carries no top-level env block"},
		note{"features", "vscode mcp.json carries no feature table"},
	)...)
}

func vscodeServerDecode(name string, m map[string]any) MCPServer {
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

func vscodeServerEncode(prev map[string]any, s MCPServer) (map[string]any, []loss.Loss) {
	kind := s.Transport
	if kind == "" {
		kind = inferTransport(s.Command, s.URL)
	}
	m := merged(prev, map[string]any{
		"type":    orNil(kind),
		"command": orNil(s.Command),
		"args":    anyList(FormatStringSlice(s.Args, "${env:%s}")),
		"cwd":     orNil(s.Cwd),
		"url":     orNil(FormatPlaceholders(s.URL, "${env:%s}")),
		"headers": anyMap(FormatStringMap(s.Headers, "${env:%s}")),
		"env":     anyMap(FormatStringMap(s.Env, "${env:%s}")),
	})
	var items []loss.Loss
	if s.Disabled {
		items = append(items, serverLoss(s, "disabled", loss.Dropped, "vscode mcp.json has no disable switch"))
	}
	return m, items
}
