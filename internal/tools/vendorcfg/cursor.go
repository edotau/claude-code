package vendorcfg

import "github.com/edotau/claude-code/internal/core/loss"

// NewCursor maps Cursor's mcp.json: mcpServers with ${env:VAR} placeholder syntax.
func NewCursor() Codec {
	return mcpOnlyCodec("cursor", FormatJSON, "mcpServers", "cursor mcp.json", "cursor mcp.json carries no hooks",
		serverShape{decode: envServerDecode, encode: cursorServerEncode})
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
