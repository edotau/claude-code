// Package menu renders grouped CLI command menus and numbered interactive prompts.
package menu

import "strings"

// DefaultGroup is used when an Item omits an explicit group heading.
const DefaultGroup = "Commands"

// Item describes one selectable or printable CLI command entry.
type Item struct {
	Group   string `json:"group,omitempty"`
	Command string `json:"command"`
	Summary string `json:"summary"`
}

// GroupSection holds all items belonging to a single menu group in display order.
type GroupSection struct {
	Name  string `json:"name"`
	Items []Item `json:"items"`
}

// DefaultItems returns the owner-facing command catalog in display order; agent-facing verbs list under `agents -h`.
func DefaultItems() []Item {
	return []Item{
		{Group: "PROVIDERS", Command: "anthropic", Summary: "start Claude Code on Anthropic or an Anthropic profile"},
		{Group: "PROVIDERS", Command: "databricks", Summary: "Databricks profiles, check and login"},
		{Group: "PROVIDERS", Command: "agents", Summary: "abilities, dispatch tree, task dispatch and agent tools"},
		{Group: "AGENTS", Command: "claude", Summary: "start Claude Code on its own login or a provider profile"},
		{Group: "AGENTS", Command: "codex", Summary: "start the Codex CLI on its own login or a provider profile"},
		{Group: "AGENTS", Command: "copilot", Summary: "start the Copilot CLI on its own login or a provider profile"},
		{Group: "AGENTS", Command: "gemini", Summary: "start agy (Gemini) on its own login or a provider profile"},
		{Group: "AGENTS", Command: "opencode", Summary: "start OpenCode on its own login or a provider profile"},
		{Group: "AUTH", Command: "gateway", Summary: "resolve model routes and loopback proxy"},
		{Group: "AUTH", Command: "network", Summary: "web search, page fetch and browser open/status"},
		{Group: "AUTH", Command: "remote", Summary: "list, probe and run commands over tailnet ssh"},
		{Group: "AUTH", Command: "tailscale", Summary: "tailnet status, machines, exit node and routes"},
		{Group: "AUTH", Command: "vault", Summary: "sealed secrets, env pins and overlays"},
		{Group: "SESSION", Command: "clean", Summary: "sweep stale temp, socket, pid and cache state"},
		{Group: "SESSION", Command: "worktree", Summary: "create, commit, land and sweep worktree lanes"},
		{Group: "DIAGNOSTICS", Command: "doctor", Summary: "read-only health checks (paths, vault, mask)"},
		{Group: "DIAGNOSTICS", Command: "usage", Summary: "token/cost ledger reports and transcript sync"},
		{Group: "SETTINGS", Command: "configure", Summary: "settings fmt/backup/restore, theme, editors"},
		{Group: "SETTINGS", Command: "install", Summary: "build binaries, seed settings and create links"},
	}
}

// ByGroup partitions items into ordered sections preserving first-seen group order.
func ByGroup(items []Item) []GroupSection {
	if len(items) == 0 {
		return nil
	}
	indexByGroup := make(map[string]int, len(items))
	var sections []GroupSection
	for _, item := range items {
		group := normalizeGroup(item.Group)
		normalized := item
		normalized.Group = group
		idx, exists := indexByGroup[group]
		if !exists {
			idx = len(sections)
			indexByGroup[group] = idx
			sections = append(sections, GroupSection{Name: group})
		}
		sections[idx].Items = append(sections[idx].Items, normalized)
	}
	return sections
}

// FilterGroup returns all items whose group matches group (case-insensitive).
func FilterGroup(items []Item, group string) []Item {
	target := strings.TrimSpace(group)
	if target == "" {
		return nil
	}
	var out []Item
	for _, item := range items {
		if strings.EqualFold(normalizeGroup(item.Group), target) {
			out = append(out, item)
		}
	}
	return out
}

// Find looks up an item by command name (exact or case-insensitive match).
func Find(items []Item, command string) (Item, bool) {
	target := strings.TrimSpace(command)
	if target == "" {
		return Item{}, false
	}
	for _, item := range items {
		if item.Command == target {
			return item, true
		}
	}
	for _, item := range items {
		if strings.EqualFold(item.Command, target) {
			return item, true
		}
	}
	return Item{}, false
}

func normalizeGroup(group string) string {
	g := strings.TrimSpace(group)
	if g == "" {
		return DefaultGroup
	}
	return g
}
