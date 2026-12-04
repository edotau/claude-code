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

// DefaultItems returns the canonical grouped CLI command catalog in display order.
func DefaultItems() []Item {
	return []Item{
		{Group: "PROVIDERS & AUTH", Command: "databricks", Summary: "Databricks profiles, check and login"},
		{Group: "PROVIDERS & AUTH", Command: "vault", Summary: "sealed secrets, env pins and overlays"},
		{Group: "PROVIDERS & AUTH", Command: "gateway", Summary: "resolve model routes and loopback proxy"},
		{Group: "AGENTS & COORDINATION", Command: "agents", Summary: "abilities, dispatch tree and task dispatch"},
		{Group: "AGENTS & COORDINATION", Command: "coord", Summary: "agent messages, claims, asks and failures"},
		{Group: "AGENTS & COORDINATION", Command: "remote", Summary: "list, probe and run commands over tailnet ssh"},
		{Group: "AGENTS & COORDINATION", Command: "pair", Summary: "serve status to paired tailnet devices"},
		{Group: "CODEGRAPH & WORKFLOWS", Command: "graph", Summary: "code graph sync, impact, callers, split, check"},
		{Group: "CODEGRAPH & WORKFLOWS", Command: "workflow", Summary: "run typed skill workflows, stream stages and list builtins"},
		{Group: "CODEGRAPH & WORKFLOWS", Command: "plan", Summary: "list ready plan tasks, lint plans, tick a task"},
		{Group: "CODEGRAPH & WORKFLOWS", Command: "worktree", Summary: "create, commit, land and sweep worktree lanes"},
		{Group: "CODEGRAPH & WORKFLOWS", Command: "review", Summary: "assemble review diffs and run review loops"},
		{Group: "MEMORY & INDEX", Command: "memory", Summary: "reindex, recall and audit the memory bank"},
		{Group: "MEMORY & INDEX", Command: "index", Summary: "build and search the instruction/skill index"},
		{Group: "DIAGNOSTICS & USAGE", Command: "doctor", Summary: "read-only health checks (paths, vault, mask)"},
		{Group: "DIAGNOSTICS & USAGE", Command: "usage", Summary: "token/cost ledger reports and transcript sync"},
		{Group: "DIAGNOSTICS & USAGE", Command: "failures", Summary: "list, report, claim and close shared failures"},
		{Group: "DIAGNOSTICS & USAGE", Command: "clean", Summary: "sweep stale temp, socket, pid and cache state"},
		{Group: "DIAGNOSTICS & USAGE", Command: "statusline", Summary: "render Claude Code statusline from stdin JSON"},
		{Group: "DIAGNOSTICS & USAGE", Command: "paths", Summary: "resolve repository, plans and drafts paths"},
		{Group: "SETUP & ENVIRONMENT", Command: "install", Summary: "build binaries, seed settings and create links"},
		{Group: "SETUP & ENVIRONMENT", Command: "configure", Summary: "settings fmt/backup/restore, theme, editors"},
		{Group: "SETUP & ENVIRONMENT", Command: "network", Summary: "web search, page fetch and browser open/status"},
		{Group: "SETUP & ENVIRONMENT", Command: "menu", Summary: "grouped command menu (--menu or --pick prompts)"},
		{Group: "SETUP & ENVIRONMENT", Command: "version", Summary: "print build version"},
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
