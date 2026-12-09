package subagents

import (
	"fmt"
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
