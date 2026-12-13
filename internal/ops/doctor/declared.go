package doctor

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/capability"
)

// mcpToolPrefix starts a permission entry that names one MCP tool: mcp__<server>__<tool>.
const mcpToolPrefix = "mcp__"

// declareFix is the verb that stores a capability row; `configure` has no capabilities page.
const declareFix = "claude-code vault overlay --set capabilities '<json>'"

// serverLaunch is the launch line of one vendor-file server; a URL server has neither field.
type serverLaunch struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

// declaresServer accepts `mcp:<name>`, or an MCP capability with the same launch line under another server name.
func declaresServer(set *capability.Set, name string, server serverLaunch) bool {
	if _, ok := set.ByID("mcp:" + name); ok {
		return true
	}
	return server.Command != "" && slices.ContainsFunc(set.Items, func(c capability.Capability) bool {
		return c.Kind == capability.KindMCP && filepath.Base(c.Command) == filepath.Base(server.Command) &&
			slices.Equal(c.Args, server.Args)
	})
}

// launchesCommand reports whether any capability runs this binary; a server on another one is the owner's own.
func launchesCommand(set *capability.Set, command string) bool {
	return command != "" && slices.ContainsFunc(set.Items, func(c capability.Capability) bool {
		return c.Command != "" && filepath.Base(c.Command) == filepath.Base(command)
	})
}

// undeclaredServers warns on a harness-launched server no MCP capability declares (D9 a); an owner's own passes.
func undeclaredServers(source string, servers map[string]json.RawMessage, set *capability.Set) []Finding {
	if set == nil {
		return nil
	}
	var out []Finding
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		var server serverLaunch
		_ = json.Unmarshal(servers[name], &server) // an entry that does not decode is judged by its name alone
		switch {
		case declaresServer(set, name, server):
		case !launchesCommand(set, server.Command):
			out = append(out, finding(StatusOK, fmt.Sprintf("%s: server %q is not the harness's; no capability declares it", source, name),
				"", ""))
		default:
			out = append(out, finding(StatusWarn, fmt.Sprintf("%s: server %q is in the file but no capability declares it", source, name),
				"", declareFix))
		}
	}
	return out
}

// undeclaredTools reports each allowed `mcp__<server>__<tool>` entry whose server capability lists tools without it.
func undeclaredTools(source string, allow []string, set *capability.Set) []Finding {
	if set == nil {
		return nil
	}
	var out []Finding
	for _, entry := range allow {
		rest, ok := strings.CutPrefix(entry, mcpToolPrefix)
		if !ok {
			continue
		}
		server, tool, found := strings.Cut(rest, "__")
		c, declared := set.ByID("mcp:" + server)
		if !found || !declared || len(c.Tools) == 0 || slices.ContainsFunc(c.Tools, func(t capability.ToolSpec) bool { return t.Name == tool }) {
			continue
		}
		out = append(out, finding(StatusWarn, fmt.Sprintf("%s: tool %q of %q is allowed but the capability does not list it", source, tool, server),
			"", declareFix))
	}
	return out
}
