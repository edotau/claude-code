package vendorcfg

import (
	"strings"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
)

// NewOpencode maps opencode.json(c) model, provider options and mcp; permission round-trips through Extra.
func NewOpencode() Codec {
	return treeCodec{
		name:    "opencode",
		format:  FormatJSONC,
		managed: []string{"model", "provider", "mcp"},
		decode:  opencodeDecode,
		encode:  opencodeEncode,
	}
}

// opencodeServers is the mcp object: local {command: [cmd, args...], environment} or remote {url}, plus enabled.
var opencodeServers = serverShape{decode: opencodeServerDecode, encode: opencodeServerEncode}

func opencodeDecode(tree map[string]any) (Config, []loss.Loss) {
	cfg := Config{MCPServers: decodeServers(obj(tree, "mcp"), opencodeServers)}
	provider, model, found := strings.Cut(str(tree, "model"), "/")
	if found {
		cfg.Provider, cfg.Model = route.ProviderID(provider), route.ModelID(model)
	} else {
		cfg.Model = route.ModelID(provider)
	}
	if opts := lookupObject(tree, opencodeOptions(cfg.Provider)); cfg.Provider != "" && opts != nil {
		cfg.BaseURL = str(opts, "baseURL")
		cfg.APIKeyEnv = envReference(str(opts, "apiKey"))
	}
	return cfg, nil
}

// opencodeOptions is the path of one provider's options object.
func opencodeOptions(p route.ProviderID) []string {
	return []string{"provider", string(p), "options"}
}

// envReference returns VAR from opencode's "{env:VAR}"; a literal key is never carried.
func envReference(s string) string {
	if name, ok := strings.CutPrefix(s, "{env:"); ok {
		return strings.TrimSuffix(name, "}")
	}
	return ""
}

func opencodeEncode(tree map[string]any, cur, next Config) []loss.Loss {
	if cur.Model != next.Model || cur.Provider != next.Provider {
		model := string(next.Model)
		if next.Provider != "" && model != "" {
			model = string(next.Provider) + "/" + model
		}
		putKey(tree, "model", model)
	}
	items := opencodeProvider(tree, cur, next)
	if !equalish(cur.MCPServers, next.MCPServers) {
		items = append(items, putServers(tree, []string{"mcp"}, next.MCPServers, opencodeServers)...)
	}
	items = append(items, dropHooks(next, "opencode hooks are plugins, not config keys")...)
	return append(items, dropUnsupported(next,
		note{"effort", "opencode sets reasoning effort per model, not globally"},
		note{"plans_directory", "opencode has no plans directory setting"},
		note{"env", "opencode.json has no env block"},
		note{"features", "opencode.json has no feature table"},
	)...)
}

// opencodeProvider updates baseURL and apiKey in the named provider's options, leaving other providers alone.
func opencodeProvider(tree map[string]any, cur, next Config) []loss.Loss {
	if sameEndpoint(cur, next) {
		return nil
	}
	if next.Provider == "" {
		return dropUnsupported(next,
			note{"base_url", "opencode keys the endpoint by provider, which is not set"},
			note{"api_key_env", "opencode keys the token by provider, which is not set"},
		)
	}
	path := opencodeOptions(next.Provider)
	prev := lookupObject(tree, path)
	key := keyValue(prev, "apiKey", envReference, "{env:%s}", next.APIKeyEnv)
	putPath(tree, path, merged(prev, map[string]any{"baseURL": orNil(next.BaseURL), "apiKey": key}))
	return nil
}

func opencodeServerDecode(name string, m map[string]any) MCPServer {
	s := MCPServer{
		Name:    name,
		URL:     str(m, "url"),
		Headers: NormalizeStringMap(stringMap(m["headers"])),
		Env:     NormalizeStringMap(stringMap(m["environment"])),
	}
	if argv := stringList(m["command"]); len(argv) > 0 {
		s.Command, s.Args = argv[0], NormalizeStringSlice(argv[1:])
	}
	switch str(m, "type") {
	case "local":
		s.Transport = TransportStdio
	case "remote":
		s.Transport = TransportHTTP
	default:
		s.Transport = inferTransport(s.Command, s.URL)
	}
	if len(s.Args) == 0 {
		s.Args = nil
	}
	if enabled, ok := m["enabled"].(bool); ok && !enabled {
		s.Disabled = true
	}
	return s
}

func opencodeServerEncode(prev map[string]any, s MCPServer) (map[string]any, []loss.Loss) {
	var enabled any
	if s.Disabled {
		enabled = false
	}
	fields := map[string]any{
		"enabled":     enabled,
		"url":         orNil(FormatPlaceholders(s.URL, "{env:%s}")),
		"headers":     anyMap(FormatStringMap(s.Headers, "{env:%s}")),
		"environment": anyMap(FormatStringMap(s.Env, "{env:%s}")),
		"command":     nil,
	}
	var items []loss.Loss
	if s.Command != "" {
		fields["type"] = "local"
		argv := append([]string{s.Command}, FormatStringSlice(s.Args, "{env:%s}")...)
		fields["command"] = anyList(argv)
	} else {
		fields["type"] = "remote"
	}
	if s.Cwd != "" {
		items = append(items, serverLoss(s, "cwd", loss.Dropped, "opencode mcp entries carry no cwd"))
	}
	if s.Transport == TransportSSE {
		items = append(items, serverLoss(s, "transport", loss.Degraded, "opencode remote servers negotiate the transport"))
	}
	return merged(prev, fields), items
}
