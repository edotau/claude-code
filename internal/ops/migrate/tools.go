package migrate

import (
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/loss"
)

// allCaps is the full canonical capability set used when expanding unrestricted subagents.
var allCaps = []ToolCap{CapRead, CapEdit, CapWrite, CapShell, CapWeb}

// antigravityReserved lists built-in Antigravity agent names that imported subagents must not shadow.
var antigravityReserved = []string{"self", "browser", "research", "deepagent", "review-agent"}

// DecodeTools maps vendor-specific tool names into canonical ToolCap values.
func DecodeTools(v Vendor, raw []string) ([]ToolCap, []loss.Loss) {
	if len(raw) == 0 {
		return nil, nil
	}
	var out []ToolCap
	var items []loss.Loss
	for _, name := range raw {
		caps := decodeOneTool(v, strings.TrimSpace(name))
		if len(caps) == 0 {
			items = append(items, loss.Loss{
				Vendor: string(v),
				Path:   "tools." + name,
				Kind:   loss.Dropped,
				Detail: "no canonical tool capability equivalent",
			})
			continue
		}
		for _, c := range caps {
			if !slices.Contains(out, c) {
				out = append(out, c)
			}
		}
	}
	return out, items
}

func decodeOneTool(v Vendor, name string) []ToolCap {
	low := strings.ToLower(name)
	switch low {
	case "read", "glob", "grep", "read_file":
		return []ToolCap{CapRead}
	case "edit", "multiedit", "edit_file":
		if v == VendorCopilot || v == VendorVSCode {
			return []ToolCap{CapEdit, CapWrite}
		}
		return []ToolCap{CapEdit}
	case "write", "write_file":
		return []ToolCap{CapWrite}
	case "bash", "execute", "run_command", "manage_task":
		return []ToolCap{CapShell}
	case "websearch", "webfetch", "search_web", "web":
		return []ToolCap{CapWeb}
	}
	return nil
}

// EncodeTools maps canonical ToolCap values into a vendor's native tool names.
// When toolsSet is false (meaning unrestricted), Antigravity expands to the full native set because an omitted
// tools list in Antigravity defaults to read-only.
func EncodeTools(v Vendor, caps []ToolCap, toolsSet bool) ([]string, []loss.Loss) {
	if !toolsSet {
		if v == VendorAntigravity {
			return encodeCapList(v, allCaps), nil
		}
		return nil, nil
	}
	if v == VendorCodex {
		return nil, []loss.Loss{{
			Vendor: string(v),
			Path:   "tools",
			Kind:   loss.Dropped,
			Detail: "codex subagents use sandbox_mode rather than per-tool grants",
		}}
	}
	return encodeCapList(v, caps), nil
}

func encodeCapList(v Vendor, caps []ToolCap) []string {
	var out []string
	for _, c := range caps {
		for _, name := range encodeOneCap(v, c) {
			if !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	return out
}

var vendorToolTable = map[Vendor]map[ToolCap][]string{
	VendorClaude: {
		CapRead:  {"Read", "Glob", "Grep"},
		CapEdit:  {"Edit"},
		CapWrite: {"Write"},
		CapShell: {"Bash"},
		CapWeb:   {"WebSearch", "WebFetch"},
	},
	VendorAntigravity: {
		CapRead:  {"read_file"},
		CapEdit:  {"edit_file"},
		CapWrite: {"write_file"},
		CapShell: {"run_command", "manage_task"},
		CapWeb:   {"search_web"},
	},
	VendorGemini: {
		CapRead:  {"read_file"},
		CapEdit:  {"edit_file"},
		CapWrite: {"write_file"},
		CapShell: {"run_command", "manage_task"},
		CapWeb:   {"search_web"},
	},
	VendorCopilot: {
		CapRead:  {"read"},
		CapEdit:  {"edit"},
		CapWrite: {"edit"},
		CapShell: {"execute"},
		CapWeb:   {"web"},
	},
	VendorVSCode: {
		CapRead:  {"read"},
		CapEdit:  {"edit"},
		CapWrite: {"edit"},
		CapShell: {"execute"},
		CapWeb:   {"web"},
	},
	VendorOpencode: {
		CapRead:  {"read", "glob", "grep"},
		CapEdit:  {"edit"},
		CapWrite: {"write"},
		CapShell: {"bash"},
		CapWeb:   {"webfetch"},
	},
}

func encodeOneCap(v Vendor, c ToolCap) []string {
	if tbl, ok := vendorToolTable[v]; ok {
		return tbl[c]
	}
	return nil
}

// SafeAntigravityAgentName prefixes built-in Antigravity agent names so imports never shadow them.
func SafeAntigravityAgentName(src Vendor, name string) string {
	if slices.Contains(antigravityReserved, strings.ToLower(name)) && src != "" {
		return string(src) + "-" + name
	}
	return name
}
