package vendorcfg

import "github.com/edotau/claude-code/internal/core/loss"

// NewVSCode maps .vscode/mcp.json: top-level "servers" with type (stdio|http|sse) and ${env:VAR} placeholders.
func NewVSCode() Codec {
	return mcpOnlyCodec("vscode", FormatJSONC, "servers", "vscode mcp.json", "vscode mcp.json carries no hooks",
		serverShape{decode: envServerDecode, encode: vscodeServerEncode})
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
