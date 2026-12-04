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

// DefaultItems returns the canonical grouped CLI command catalog.
func DefaultItems() []Item {
	return []Item{
		{Group: "Codegraph", Command: "graph", Summary: "sync, query, impact, cycles, and layer checks"},
		{Group: "Providers & Auth", Command: "anthropic", Summary: "launch interactive Anthropic session"},
		{Group: "Providers & Auth", Command: "databricks", Summary: "Databricks login, profiles, and model checks"},
		{Group: "Providers & Auth", Command: "vault", Summary: "manage sealed secrets and configuration overlays"},
		{Group: "Agents & Routing", Command: "claude", Summary: "launch Claude Code interactive agent"},
		{Group: "Agents & Routing", Command: "codex", Summary: "launch OpenAI Codex interactive agent"},
		{Group: "Agents & Routing", Command: "copilot", Summary: "launch GitHub Copilot interactive agent"},
		{Group: "Agents & Routing", Command: "gemini", Summary: "launch Google Gemini interactive agent"},
		{Group: "Agents & Routing", Command: "opencode", Summary: "launch OpenCode interactive agent"},
		{Group: "Agents & Routing", Command: "gateway", Summary: "resolve routes and manage local model proxy"},
		{Group: "Agents & Routing", Command: "agents", Summary: "dispatch, monitor, message, and sync subagents"},
		{Group: "Plans, Workflows & Lanes", Command: "plan", Summary: "inspect plan readiness, tasks, lint, and paths"},
		{Group: "Plans, Workflows & Lanes", Command: "worktree", Summary: "create, commit, land, and clean worktree lanes"},
		{Group: "Plans, Workflows & Lanes", Command: "review", Summary: "run multi-family review loops and simplify pass"},
		{Group: "Memory & Index", Command: "memory", Summary: "search, recall, remember, and maintain notes"},
		{Group: "Memory & Index", Command: "index", Summary: "build and search instruction and skill indexes"},
		{Group: "Diagnostics & Usage", Command: "doctor", Summary: "run read-only health and configuration checks"},
		{Group: "Diagnostics & Usage", Command: "usage", Summary: "inspect token, cost, and quota usage reports"},
		{Group: "Diagnostics & Usage", Command: "failures", Summary: "view and manage open failure board entries"},
		{Group: "Diagnostics & Usage", Command: "clean", Summary: "prune stale runtime state and temporary artifacts"},
		{Group: "Setup & Environment", Command: "install", Summary: "build binaries, links, tools, and LaunchAgents"},
		{Group: "Setup & Environment", Command: "configure", Summary: "guided setup and settings backup or restore"},
		{Group: "Setup & Environment", Command: "network", Summary: "web search, browser bridge, and remote attach"},
		{Group: "Setup & Environment", Command: "tailscale", Summary: "inspect or pair Tailscale mesh endpoints"},
		{Group: "Setup & Environment", Command: "vscode", Summary: "sync VS Code settings, keybindings, and models"},
		{Group: "Setup & Environment", Command: "desktop", Summary: "sync Claude Desktop MCP and model configuration"},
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
