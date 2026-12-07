package capability

import (
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
)

// ToolSpec describes one tool's effects; idempotence does not imply read-only access or TTL cacheability.
type ToolSpec struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Access      Access `json:"access"`
	Idempotent  bool   `json:"idempotent"`
	Cacheable   bool   `json:"cacheable,omitempty"`
}

// Capability is a vendor-neutral declaration; commands and checks are data, never executed by core.
type Capability struct {
	ID        string            `json:"id"`
	Kind      Kind              `json:"kind"`
	Summary   string            `json:"summary,omitempty"`
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	Check     []string          `json:"check,omitempty"`
	URL       string            `json:"url,omitempty"`
	Transport Transport         `json:"transport,omitempty"`
	Env       map[string]string `json:"env,omitempty"` // non-secret values or vault references, never credential bytes
	Tools     []ToolSpec        `json:"tools,omitempty"`
	Runners   []route.Runner    `json:"runners,omitempty"` // empty uses kind defaults; explicit lists replace defaults
	Agents    []route.AgentID   `json:"agents,omitempty"`  // empty applies to all canonical agents
	Access    Access            `json:"access"`
	Enabled   bool              `json:"enabled"`
}

// AppliesTo selects enabled declarations for concrete execution targets; it never consults ambient configuration.
func (c Capability) AppliesTo(agent route.AgentID, runner route.Runner) bool {
	if !c.Enabled || !c.Kind.Valid() || !agent.Valid() || !runner.Valid() {
		return false
	}
	if len(c.Agents) > 0 && !slices.Contains(c.Agents, agent) {
		return false
	}
	if len(c.Runners) > 0 {
		return slices.Contains(c.Runners, runner)
	}
	return c.Kind.defaultRunner(runner)
}

// SecretPrefix marks an Env value that names a vault secret (`@secret:<NAME>`) instead of holding a value.
const SecretPrefix = "@secret:"

// SecretRefs maps each Env name whose value is a vault reference to the secret's name; values never appear here.
func (c Capability) SecretRefs() map[string]string {
	var refs map[string]string
	for env, v := range c.Env {
		if name, ok := strings.CutPrefix(v, SecretPrefix); ok && name != "" {
			if refs == nil {
				refs = map[string]string{}
			}
			refs[env] = name
		}
	}
	return refs
}
