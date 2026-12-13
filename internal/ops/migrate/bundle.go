// Package migrate provides bidirectional discovery, planning, conversion, atomic apply, and rollback of agent settings.
package migrate

import (
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

// Vendor names an external agent or editor supported by bidirectional migration.
type Vendor string

const (
	VendorClaude        Vendor = "claude"
	VendorCodex         Vendor = "codex"
	VendorCopilot       Vendor = "copilot"
	VendorGemini        Vendor = "gemini"
	VendorAntigravity   Vendor = "antigravity"
	VendorOpencode      Vendor = "opencode"
	VendorCursor        Vendor = "cursor"
	VendorPi            Vendor = "pi"
	VendorClaudeDesktop Vendor = "claude-desktop"
	VendorVSCode        Vendor = "vscode"
)

// AllVendors returns every supported vendor in canonical order.
func AllVendors() []Vendor {
	return []Vendor{
		VendorClaude, VendorCodex, VendorCopilot, VendorGemini, VendorAntigravity,
		VendorOpencode, VendorCursor, VendorPi, VendorClaudeDesktop, VendorVSCode,
	}
}

// ValidVendor reports whether v is a known migration vendor.
func ValidVendor(v Vendor) bool {
	return slices.Contains(AllVendors(), v)
}

// ParseVendor resolves canonical vendor IDs and short surface aliases ("desktop", "agy").
func ParseVendor(raw string) (Vendor, bool) {
	switch strings.TrimSpace(raw) {
	case "desktop":
		return VendorClaudeDesktop, true
	case "agy":
		return VendorAntigravity, true
	default:
		v := Vendor(strings.TrimSpace(raw))
		return v, ValidVendor(v)
	}
}

// Kind selects one category of agent settings to migrate.
type Kind string

const (
	KindMCP      Kind = "mcp"
	KindSkills   Kind = "skills"
	KindCommands Kind = "commands"
	KindAgents   Kind = "agents"
	KindRules    Kind = "rules"
	KindConfig   Kind = "config"
)

// DefaultKinds returns the portable setting kinds migrated by default (config is opt-in).
func DefaultKinds() []Kind {
	return []Kind{KindMCP, KindSkills, KindCommands, KindAgents, KindRules}
}

// Scope selects user-global, workspace-local, or both setting locations.
type Scope string

const (
	ScopeUser      Scope = "user"
	ScopeWorkspace Scope = "workspace"
	ScopeBoth      Scope = "both"
)

// ConflictPolicy controls how name collisions in a target vendor are resolved.
type ConflictPolicy string

const (
	ConflictSkip    ConflictPolicy = "skip"
	ConflictPrefix  ConflictPolicy = "prefix"
	ConflictReplace ConflictPolicy = "replace"
)

// RuleTrigger classifies when an instruction rule applies.
type RuleTrigger string

const (
	TriggerAlwaysOn      RuleTrigger = "always_on"
	TriggerGlob          RuleTrigger = "glob"
	TriggerModelDecision RuleTrigger = "model_decision"
	TriggerManual        RuleTrigger = "manual"
)

// ToolCap is a vendor-neutral subagent tool capability.
type ToolCap string

const (
	CapRead  ToolCap = "read"
	CapEdit  ToolCap = "edit"
	CapWrite ToolCap = "write"
	CapShell ToolCap = "shell"
	CapWeb   ToolCap = "web"
)

// Bundle is the vendor-neutral intermediate representation of an agent's portable settings.
type Bundle struct {
	Sources    []Vendor          `json:"sources,omitempty"`
	MCPServers []MCPItem         `json:"mcp_servers,omitempty"`
	Skills     []Skill           `json:"skills,omitempty"`
	Commands   []Command         `json:"commands,omitempty"`
	Subagents  []Subagent        `json:"subagents,omitempty"`
	Rules      []Rule            `json:"rules,omitempty"`
	Config     *vendorcfg.Config `json:"config,omitempty"`
}

// MCPItem pairs a neutral vendorcfg.MCPServer with its origin vendor and scope.
type MCPItem struct {
	Source Vendor              `json:"source"`
	Scope  Scope               `json:"scope"`
	Server vendorcfg.MCPServer `json:"server"`
}

// Skill is one SKILL.md directory with optional auxiliary files (scripts/, references/, assets/).
type Skill struct {
	Source      Vendor         `json:"source"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Body        string         `json:"body"`
	Dir         string         `json:"dir,omitempty"`
	AllowedTool []string       `json:"allowed_tools,omitempty"`
	NoModel     bool           `json:"disable_model_invocation,omitempty"`
	Extra       map[string]any `json:"extra,omitempty"`
}

// Command is one slash command or prompt template using neutral {{args}} placeholders.
type Command struct {
	Source      Vendor `json:"source"`
	Name        string `json:"name"`
	Description string `json:"description"`
	ArgHint     string `json:"argument_hint,omitempty"`
	Body        string `json:"body"`
}

// Subagent is one agent definition with canonical tool capabilities.
type Subagent struct {
	Source      Vendor         `json:"source"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Prompt      string         `json:"prompt"`
	Tools       []ToolCap      `json:"tools,omitempty"` // nil means unrestricted (all tools)
	ToolsSet    bool           `json:"tools_set,omitempty"`
	Model       string         `json:"model,omitempty"`
	MaxTurns    int            `json:"max_turns,omitempty"`
	Extra       map[string]any `json:"extra,omitempty"`
}

// Rule is one always-on instruction document or scoped/glob rule.
type Rule struct {
	Source      Vendor      `json:"source"`
	Scope       Scope       `json:"scope"`
	Name        string      `json:"name"`
	Trigger     RuleTrigger `json:"trigger"`
	Globs       []string    `json:"globs,omitempty"`
	Description string      `json:"description,omitempty"`
	Body        string      `json:"body"`
}

// Options configures Discover, Plan, and Apply.
type Options struct {
	From         []Vendor
	To           []Vendor
	Kinds        []Kind
	Scope        Scope
	Conflict     ConflictPolicy
	PluginName   string // Antigravity plugin folder name (default "migrated-settings")
	LinkSkills   bool   // Symlink skills into ~/.agents/skills instead of copying when supported
	FlattenRules bool   // Inline always_on rules for targets without a rules/ directory
	BridgeSSE    bool   // Rewrite legacy SSE servers to "npx -y mcp-remote <url>" when target lacks SSE
}

// OpAction classifies a planned filesystem mutation.
type OpAction string

const (
	OpWrite   OpAction = "write"
	OpSymlink OpAction = "symlink"
	OpCopyDir OpAction = "copy_dir"
)

// FileOp is one planned write, symlink, or directory copy produced by Plan.
type FileOp struct {
	Vendor    Vendor   `json:"vendor"`
	Kind      Kind     `json:"kind"`
	Action    OpAction `json:"action"`
	Path      string   `json:"path"`
	SourceDir string   `json:"source_dir,omitempty"` // for OpCopyDir or OpSymlink
	Content   []byte   `json:"-"`                    // omitted from JSON so secrets are never echoed
	Bytes     int      `json:"bytes,omitempty"`
	Existed   bool     `json:"existed,omitempty"`
	Summary   string   `json:"summary,omitempty"`
}

// PlanResult is the dry-run output of Plan.
type PlanResult struct {
	From     []Vendor    `json:"from"`
	To       []Vendor    `json:"to"`
	Ops      []FileOp    `json:"ops,omitempty"`
	Loss     loss.Report `json:"loss"`
	Warnings []string    `json:"warnings,omitempty"`
}

// ApplyResult records an applied migration run and its rollback location.
type ApplyResult struct {
	RunID     string   `json:"run_id"`
	BackupDir string   `json:"backup_dir"`
	Applied   int      `json:"applied"`
	Paths     []string `json:"paths,omitempty"`
}

// Inventory summarizes what settings exist across installed vendors without exposing secret values.
type Inventory struct {
	Vendors []VendorInventory `json:"vendors,omitempty"`
}

// VendorInventory lists discovered item names for one vendor.
type VendorInventory struct {
	Vendor     Vendor   `json:"vendor"`
	Root       string   `json:"root"`
	MCPServers []string `json:"mcp_servers,omitempty"`
	Skills     []string `json:"skills,omitempty"`
	Commands   []string `json:"commands,omitempty"`
	Subagents  []string `json:"subagents,omitempty"`
	Rules      []string `json:"rules,omitempty"`
}

func (o Options) hasKind(k Kind) bool {
	kinds := o.Kinds
	if len(kinds) == 0 {
		kinds = DefaultKinds()
	}
	return slices.Contains(kinds, k)
}

func (o Options) effectiveScope() Scope {
	if o.Scope == "" {
		return ScopeUser
	}
	return o.Scope
}

func (o Options) effectiveConflict() ConflictPolicy {
	if o.Conflict == "" {
		return ConflictSkip
	}
	return o.Conflict
}

func (o Options) effectivePluginName() string {
	if o.PluginName == "" {
		return "migrated-settings"
	}
	return o.PluginName
}
