package subagents

import (
	"fmt"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
)

// RosterEntry is the typed frontmatter contract of one agents/<name>.md roster definition.
type RosterEntry struct {
	Name            string     `yaml:"name" json:"name"`
	Description     string     `yaml:"description" json:"description"`
	Color           string     `yaml:"color" json:"color,omitempty"`
	Tools           []string   `yaml:"tools" json:"tools,omitempty"`
	DisallowedTools []string   `yaml:"disallowedTools" json:"disallowed_tools,omitempty"`
	Uses            []string   `yaml:"uses" json:"uses,omitempty"`
	Model           string     `yaml:"model" json:"model,omitempty"`
	Provider        string     `yaml:"provider" json:"provider,omitempty"`
	Pool            string     `yaml:"pool" json:"pool,omitempty"`
	MaxTurns        int        `yaml:"maxTurns" json:"max_turns,omitempty"`
	MaxParallel     int        `yaml:"maxParallel" json:"max_parallel,omitempty"`
	ReadOnly        bool       `yaml:"readOnly" json:"read_only,omitempty"`
	OmitClaudeMd    bool       `yaml:"omitClaudeMd" json:"omit_claude_md,omitempty"`
	Relay           *RelaySpec `yaml:"relay" json:"relay,omitempty"`
	SystemPrompt    string     `yaml:"-" json:"system_prompt,omitempty"`
	Path            string     `yaml:"-" json:"path,omitempty"`
}

// RelaySpec scopes a prompt body to Host; agents sync projects every other host a dispatch relay with Description.
type RelaySpec struct {
	Host        string `yaml:"host" json:"host"`
	Description string `yaml:"description" json:"description,omitempty"`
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

// LeafPrompt returns the worker prompt with any Relay Dispatch H2 section stripped so leaves never self-relay.
func (r RosterEntry) LeafPrompt() string {
	if r.OmitClaudeMd {
		return ""
	}
	return r.withoutSections("Invocation", "Relay Dispatch")
}

func (r RosterEntry) withoutSections(titles ...string) string {
	raw := strings.TrimSpace(r.SystemPrompt)
	hasAny := false
	for _, t := range titles {
		if strings.Contains(raw, t) {
			hasAny = true
			break
		}
	}
	if !hasAny {
		return raw
	}
	var b strings.Builder
	b.Grow(len(raw))
	var fenceChar byte
	fenceLen := 0
	skip, first := false, true
	for line := range strings.SplitSeq(raw, "\n") {
		clean := strings.TrimRight(line, "\r")
		fenceChar, fenceLen = r.nextFence(clean, fenceChar, fenceLen)
		if fenceLen == 0 && strings.HasPrefix(clean, "## ") {
			title := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(clean[3:]), "#"))
			skip = slices.Contains(titles, title)
		}
		if !skip {
			if !first {
				b.WriteByte('\n')
			}
			b.WriteString(clean)
			first = false
		}
	}
	return strings.TrimSpace(b.String())
}

func (RosterEntry) nextFence(line string, curChar byte, curLen int) (byte, int) {
	trimmed := strings.TrimLeft(line, " \t")
	if len(trimmed) < 3 || (trimmed[0] != '`' && trimmed[0] != '~') {
		return curChar, curLen
	}
	ch := trimmed[0]
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return curChar, curLen
	}
	if curLen == 0 {
		return ch, n
	}
	if ch == curChar && n >= curLen && strings.TrimSpace(trimmed[n:]) == "" {
		return 0, 0
	}
	return curChar, curLen
}

// WorkerPrompt returns the leaf system prompt for direct execution; thin relay entries inherit claude.md only
// when wantContract is true (a BriefRole or structured Handback contract is requested).
func (r RosterEntry) WorkerPrompt(roster Roster, wantContract bool) string {
	if !r.OmitClaudeMd {
		return r.LeafPrompt()
	}
	if !wantContract {
		return ""
	}
	if claude, ok := roster.Lookup("claude"); ok {
		return claude.LeafPrompt()
	}
	return ""
}

// ApplyToSpec fills unset agent metadata, tool filters, turn limits, and leaf system prompt onto spec.
func (r RosterEntry) ApplyToSpec(spec *LaunchSpec, roster Roster, wantContract bool) {
	if spec == nil {
		return
	}
	if spec.AgentType == "" && strings.TrimSpace(r.Name) != "" {
		spec.AgentType = strings.TrimSpace(r.Name)
	}
	if spec.SystemPrompt == "" {
		spec.SystemPrompt = r.WorkerPrompt(roster, wantContract)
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
