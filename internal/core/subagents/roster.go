package subagents

import (
	"fmt"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
)

// RosterEntry is the typed frontmatter contract of one agents/<name>.md roster definition.
type RosterEntry struct {
	Name            string   `yaml:"name" json:"name"`
	Description     string   `yaml:"description" json:"description"`
	Color           string   `yaml:"color" json:"color,omitempty"`
	Tools           []string `yaml:"tools" json:"tools,omitempty"`
	DisallowedTools []string `yaml:"disallowedTools" json:"disallowed_tools,omitempty"`
	Uses            []string `yaml:"uses" json:"uses,omitempty"`
	Model           string   `yaml:"model" json:"model,omitempty"`
	Provider        string   `yaml:"provider" json:"provider,omitempty"`
	Pool            string   `yaml:"pool" json:"pool,omitempty"`
	MaxTurns        int      `yaml:"maxTurns" json:"max_turns,omitempty"`
	MaxParallel     int      `yaml:"maxParallel" json:"max_parallel,omitempty"`
	ReadOnly        bool     `yaml:"readOnly" json:"read_only,omitempty"`
	OmitClaudeMd    bool     `yaml:"omitClaudeMd" json:"omit_claude_md,omitempty"`
	SystemPrompt    string   `yaml:"-" json:"system_prompt,omitempty"`
	Path            string   `yaml:"-" json:"path,omitempty"`
}

// Validate checks a roster entry's required fields and typed bounds, returning human-readable problems.
func (r RosterEntry) Validate() []string {
	var problems []string
	if strings.TrimSpace(r.Name) == "" {
		problems = append(problems, "missing name")
	}
	if strings.TrimSpace(r.Description) == "" {
		problems = append(problems, "missing description")
	}
	if r.MaxTurns < 0 {
		problems = append(problems, fmt.Sprintf("negative maxTurns (%d)", r.MaxTurns))
	}
	if r.MaxParallel < 0 {
		problems = append(problems, fmt.Sprintf("negative maxParallel (%d)", r.MaxParallel))
	}
	return problems
}

// Roster is a slice of roster entries with case-insensitive lookup.
type Roster []RosterEntry

// Lookup returns the first entry matching name case-insensitively.
func (r Roster) Lookup(name string) (RosterEntry, bool) {
	want := strings.TrimSpace(name)
	if want == "" {
		return RosterEntry{}, false
	}
	for _, entry := range r {
		if strings.EqualFold(strings.TrimSpace(entry.Name), want) {
			return entry, true
		}
	}
	return RosterEntry{}, false
}

// EffectiveReadOnly reports true when ReadOnly is set or both Write and Edit are disallowed (e.g. agents/Explore.md).
func (r RosterEntry) EffectiveReadOnly() bool {
	if r.ReadOnly {
		return true
	}
	var noWrite, noEdit bool
	for _, tool := range r.DisallowedTools {
		switch strings.ToLower(strings.TrimSpace(tool)) {
		case "write":
			noWrite = true
		case "edit":
			noEdit = true
		}
	}
	return noWrite && noEdit
}

// ApplyDefaults copies unset typed defaults from the roster entry onto b without overwriting caller-set fields.
func (r RosterEntry) ApplyDefaults(b *Brief) {
	if b == nil {
		return
	}
	if b.AgentType == "" && strings.TrimSpace(r.Name) != "" {
		b.AgentType = strings.TrimSpace(r.Name)
	}
	if b.Route.Agent == "" {
		if ag := route.AgentID(strings.ToLower(strings.TrimSpace(r.Name))); ag.Valid() {
			b.Route.Agent = ag
		}
	}
	if b.Route.Model == "" && r.Model != "" && !r.OmitClaudeMd && !strings.EqualFold(strings.TrimSpace(r.Model), "inherit") {
		b.Route.Model = route.ModelID(r.Model)
	}
	if b.Route.Provider == "" && r.Provider != "" {
		b.Route.Provider = route.ProviderID(r.Provider)
	}
	if b.Route.Pool == "" && r.Pool != "" {
		b.Route.Pool = route.Pool(r.Pool)
	}
	if r.EffectiveReadOnly() && len(b.Owns) == 0 {
		b.ReadOnly = true
	}
}

// IsRelayWrapper reports true for thin Claude CLI forwarding wrappers (omitClaudeMd: true).
func (r RosterEntry) IsRelayWrapper() bool { return r.OmitClaudeMd }

// GetDescription returns the trimmed roster description.
func (r RosterEntry) GetDescription() string { return strings.TrimSpace(r.Description) }

// GetCapabilities returns a copy of the declared tool/MCP capabilities from frontmatter uses.
func (r RosterEntry) GetCapabilities() []string { return slices.Clone(r.Uses) }

// GetSystemPrompt returns the Markdown body for real worker entries, or empty for thin relay wrappers.
func (r RosterEntry) GetSystemPrompt() string {
	if r.OmitClaudeMd {
		return ""
	}
	return strings.TrimSpace(r.SystemPrompt)
}

// LeafSystemPrompt returns the worker prompt with any Relay Dispatch H2 section stripped so leaves never self-relay.
func (r RosterEntry) LeafSystemPrompt() string {
	if r.OmitClaudeMd {
		return ""
	}
	return r.withoutRelaySection()
}

func (r RosterEntry) withoutRelaySection() string {
	text := strings.TrimSpace(r.SystemPrompt)
	const header = "\n## Relay Dispatch"
	idx := strings.Index(text, header)
	if idx < 0 {
		if strings.HasPrefix(text, "## Relay Dispatch") {
			idx = 0
		} else {
			return text
		}
	}
	rest := text[idx+len(header):]
	if next := strings.Index(rest, "\n## "); next >= 0 {
		return strings.TrimSpace(text[:idx] + "\n" + rest[next+1:])
	}
	return strings.TrimSpace(text[:idx])
}

// WorkerSystemPrompt returns the leaf system prompt for direct execution; thin relay entries inherit claude.md only
// when wantContract is true (a BriefRole or structured Handback contract is requested).
func (r RosterEntry) WorkerSystemPrompt(roster Roster, wantContract bool) string {
	if !r.OmitClaudeMd {
		return r.LeafSystemPrompt()
	}
	if !wantContract {
		return ""
	}
	if claude, ok := roster.Lookup("claude"); ok {
		return claude.LeafSystemPrompt()
	}
	return ""
}

// SystemPromptFor returns the prompt for mode: RunModeInSession preserves the full authored agents/<name>.md body,
// while RunModeDispatch and RunModeDirectLeaf return the terminal leaf prompt (suppressing omitClaudeMd relay prose).
func (r RosterEntry) SystemPromptFor(mode AgentRunMode, roster Roster, wantContract bool) string {
	if mode == RunModeInSession {
		return strings.TrimSpace(r.SystemPrompt)
	}
	return r.WorkerSystemPrompt(roster, wantContract)
}

// ApplyToLaunchSpec fills unset agent metadata, tool filters, turn limits, and mode-aware system prompt onto spec.
func (r RosterEntry) ApplyToLaunchSpec(spec *LaunchSpec, mode AgentRunMode, roster Roster, wantContract bool) {
	if spec == nil {
		return
	}
	if spec.AgentType == "" && strings.TrimSpace(r.Name) != "" {
		spec.AgentType = strings.TrimSpace(r.Name)
	}
	if spec.SystemPrompt == "" {
		spec.SystemPrompt = r.SystemPromptFor(mode, roster, wantContract)
	}
	if !r.OmitClaudeMd {
		if len(spec.AllowedTools) == 0 && len(r.Tools) > 0 {
			spec.AllowedTools = slices.Clone(r.Tools)
		}
		if len(spec.DisallowedTools) == 0 && len(r.DisallowedTools) > 0 {
			spec.DisallowedTools = slices.Clone(r.DisallowedTools)
		}
		if spec.MaxTurns == 0 && r.MaxTurns > 0 {
			spec.MaxTurns = r.MaxTurns
		}
	}
	spec.ReadOnly = spec.ReadOnly || r.EffectiveReadOnly()
}
