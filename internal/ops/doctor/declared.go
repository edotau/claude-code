package doctor

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/capability"
)

// mcpToolPrefix starts a permission entry that names one MCP tool: mcp__<server>__<tool>.
const mcpToolPrefix = "mcp__"

// undeclaredServers reports each vendor-file server that no `mcp:<name>` capability declares (D9 a); informational.
func undeclaredServers(source string, servers map[string]json.RawMessage, set *capability.Set) []Finding {
	if set == nil {
		return nil
	}
	var out []Finding
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		if _, ok := set.ByID("mcp:" + name); !ok {
			out = append(out, finding(StatusWarn, fmt.Sprintf("%s: server %q is in the file but no capability declares it", source, name),
				"", "claude-code configure capabilities"))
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
			"", "claude-code configure capabilities"))
	}
	return out
}
