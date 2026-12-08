package vendorcfg

import (
	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
)

// NewGemini returns the codec for gemini's settings.json: model, mcpServers and hooks.
func NewGemini() Codec {
	return treeCodec{
		name:    "gemini",
		format:  FormatJSON,
		managed: []string{"model", "mcpServers", "hooks"},
		decode:  geminiDecode,
		encode:  geminiEncode,
	}
}

// geminiServers is the settings.json server object: command/args/env for stdio, url for SSE, httpUrl for HTTP.
var geminiServers = serverShape{decode: geminiServerDecode, encode: geminiServerEncode}

func geminiDecode(tree map[string]any) (Config, []loss.Loss) {
	hooks, items := decodeHookGroups(obj(tree, "hooks"))
	return Config{
		Model:      route.ModelID(geminiModel(tree["model"])),
		MCPServers: decodeServers(obj(tree, "mcpServers"), geminiServers),
		Hooks:      hooks,
	}, items
}

// geminiModel reads the current {"name": ...} form or the older plain string.
func geminiModel(v any) string {
	switch m := v.(type) {
	case string:
		return m
	case map[string]any:
		return str(m, "name")
	}
	return ""
}

func geminiEncode(tree map[string]any, cur, next Config) []loss.Loss {
	if cur.Model != next.Model {
		if _, plain := tree["model"].(string); plain {
			putKey(tree, "model", string(next.Model))
		} else {
			putPath(tree, []string{"model", "name"}, string(next.Model))
		}
	}
	var items []loss.Loss
	if !equalish(cur.MCPServers, next.MCPServers) {
		items = putServers(tree, []string{"mcpServers"}, next.MCPServers, geminiServers)
	}
	if !equalish(cur.Hooks, next.Hooks) {
		putHookGroups(tree, "hooks", next.Hooks)
	}
	return append(items, dropUnsupported(next,
		note{"effort", "gemini settings carry no reasoning effort"},
		note{"provider", "gemini takes its gateway from AGY_LLM_GATEWAY_* variables"},
		note{"base_url", "gemini takes the endpoint from AGY_LLM_GATEWAY_URL"},
		note{"api_key_env", "gemini takes the token from AGY_LLM_GATEWAY_API_KEY"},
		note{"plans_directory", "gemini has no plans directory setting"},
		note{"env", "gemini settings have no env block"},
		note{"features", "gemini settings have no feature table"},
	)...)
}

func geminiServerDecode(name string, m map[string]any) MCPServer {
	s := MCPServer{
		Name:    name,
		Command: str(m, "command"),
		Args:    stringList(m["args"]),
		Cwd:     str(m, "cwd"),
		Headers: stringMap(m["headers"]),
		Env:     stringMap(m["env"]),
	}
	switch {
	case s.Command != "":
		s.Transport = TransportStdio
	case str(m, "httpUrl") != "":
		s.Transport, s.URL = TransportHTTP, str(m, "httpUrl")
	case str(m, "url") != "":
		s.Transport, s.URL = TransportSSE, str(m, "url")
	}
	return s
}

func geminiServerEncode(prev map[string]any, s MCPServer) (map[string]any, []loss.Loss) {
	fields := map[string]any{
		"command": orNil(s.Command),
		"args":    anyList(s.Args),
		"cwd":     orNil(s.Cwd),
		"headers": anyMap(s.Headers),
		"env":     anyMap(s.Env),
		"url":     nil,
		"httpUrl": nil,
	}
	if s.Transport == TransportSSE {
		fields["url"] = orNil(s.URL)
	} else {
		fields["httpUrl"] = orNil(s.URL)
	}
	var items []loss.Loss
	if s.Disabled {
		items = append(items, serverLoss(s, "disabled", loss.Dropped, "gemini excludes servers in mcp.excluded, not here"))
	}
	return merged(prev, fields), items
}
