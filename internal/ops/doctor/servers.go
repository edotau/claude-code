package doctor

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

// MCPSource is one config file that may declare servers; Name labels its rows, so findings carry no path.
type MCPSource struct {
	Name string
	Path string
}

// MCP inventories configuration only; it never connects to or starts a server. A non-nil set also reports
// servers and allowed tools that no capability declares.
func MCP(sources []MCPSource, repo string, set *capability.Set) Check {
	return NewCheck("mcp", "mcp", func(ctx context.Context) []Finding {
		var out []Finding
		for _, source := range sources {
			if ctx.Err() != nil {
				return append(out, finding(StatusSkip, "MCP inventory canceled", "", ""))
			}
			out = append(out, mcpFile(source, repo, set)...)
		}
		return out
	})
}

func mcpFile(source MCPSource, repo string, set *capability.Set) []Finding {
	raw, err := os.ReadFile(source.Path)
	if os.IsNotExist(err) {
		return []Finding{finding(StatusSkip, source.Name+": not configured", "", "")}
	}
	if err != nil {
		return []Finding{finding(StatusWarn, source.Name+": config unreadable", "", "")}
	}
	var doc struct {
		Servers     map[string]json.RawMessage `json:"mcpServers"`
		Projects    map[string]json.RawMessage `json:"projects"`
		Permissions struct {
			Allow []string `json:"allow"`
		} `json:"permissions"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return []Finding{finding(StatusWarn, source.Name+": config does not decode", "", "")}
	}
	out := mcpEntries(source.Name, doc.Servers)
	out = append(out, undeclaredServers(source.Name, doc.Servers, set)...)
	out = append(out, undeclaredTools(source.Name, doc.Permissions.Allow, set)...)
	if project, ok := doc.Projects[repo]; ok {
		var local struct {
			Servers map[string]json.RawMessage `json:"mcpServers"`
		}
		if json.Unmarshal(project, &local) != nil {
			return append(out, finding(StatusWarn, source.Name+": project MCP config does not decode", "", ""))
		}
		out = append(out, mcpEntries(source.Name+" project", local.Servers)...)
		out = append(out, undeclaredServers(source.Name+" project", local.Servers, set)...)
	}
	return out
}

func mcpEntries(source string, servers map[string]json.RawMessage) []Finding {
	if len(servers) == 0 {
		return []Finding{finding(StatusOK, source+": no MCP servers", "", "")}
	}
	var out []Finding
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		var server struct {
			Type    string `json:"type"`
			Command string `json:"command"`
			URL     string `json:"url"`
		}
		transport := "unknown"
		if json.Unmarshal(servers[name], &server) == nil {
			transport = mcpTransport(server.Type, server.Command, server.URL)
		}
		st := StatusOK
		if transport == "unknown" {
			st = StatusWarn
		}
		out = append(out, finding(st, fmt.Sprintf("%s: %q (%s)", source, name, transport), "", ""))
	}
	return out
}

// mcpTransport whitelists transport vocabulary so a malformed field cannot disclose a URL or command.
func mcpTransport(kind, command, url string) string {
	switch kind {
	case vendorcfg.TransportHTTP, vendorcfg.TransportSSE, vendorcfg.TransportStdio:
		return kind
	case "":
		if command != "" {
			return vendorcfg.TransportStdio
		}
		if url != "" {
			return vendorcfg.TransportHTTP
		}
	}
	return "unknown"
}
