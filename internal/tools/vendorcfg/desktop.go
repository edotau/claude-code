package vendorcfg

import "github.com/edotau/claude-code/internal/core/loss"

// NewClaudeDesktop maps claude_desktop_config.json: mcpServers only, leaving desktop preferences untouched.
func NewClaudeDesktop() Codec {
	return mcpOnlyCodec("claude-desktop", FormatJSON, "mcpServers", "claude desktop config", "claude desktop config carries no hooks",
		serverShape{decode: desktopServerDecode, encode: desktopServerEncode})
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
