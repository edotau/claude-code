package route

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"
)

// PoolRole identifies whether a pool tier serves as a middle coordinator or a leaf swarm worker.
type PoolRole string

const (
	PoolRoleMiddle PoolRole = "middle"
	PoolRoleLeaf   PoolRole = "leaf"
)

// Valid reports whether r is a known pool role.
func (r PoolRole) Valid() bool {
	return r == PoolRoleMiddle || r == PoolRoleLeaf
}

// TierPoolSpec defines the JSON-backed routing, roster agent_type, and concurrency bounds of one pool tier.
type TierPoolSpec struct {
	AgentType      string   `json:"agent_type"`
	Route          Overlay  `json:"route"`
	WarmWorkers    int      `json:"warm_workers,omitempty"`
	MaxWorkers     int      `json:"max_workers,omitempty"`
	IdleTTLSeconds int      `json:"idle_ttl_seconds,omitempty"`
	SpreadProfiles bool     `json:"spread_profiles,omitempty"`
	Capabilities   []string `json:"capabilities,omitempty"`
}

// Valid checks that the tier names an agent_type, carries a valid overlay, and has non-negative worker bounds.
func (s TierPoolSpec) Valid() bool {
	if strings.TrimSpace(s.AgentType) == "" || !s.Route.Valid() {
		return false
	}
	if s.WarmWorkers < 0 || s.MaxWorkers < 0 || s.IdleTTLSeconds < 0 {
		return false
	}
	return s.MaxWorkers == 0 || s.MaxWorkers >= s.WarmWorkers
}

// EffectiveMaxWorkers returns MaxWorkers when positive, otherwise fallback.
func (s TierPoolSpec) EffectiveMaxWorkers(fallback int) int {
	if s.MaxWorkers > 0 {
		return s.MaxWorkers
	}
	return fallback
}

// IdleTTL returns IdleTTLSeconds as a duration (0 means no idle expiry).
func (s TierPoolSpec) IdleTTL() time.Duration {
	if s.IdleTTLSeconds <= 0 {
		return 0
	}
	return time.Duration(s.IdleTTLSeconds) * time.Second
}

// Clone returns a deep copy of s so callers cannot alias slices or env maps.
func (s TierPoolSpec) Clone() TierPoolSpec {
	out := s
	out.Capabilities = slices.Clone(s.Capabilities)
	if len(s.Route.Env) > 0 {
		out.Route.Env = maps.Clone(s.Route.Env)
	}
	return out
}

// EffectiveOverlay merges delta over s.Route, filling Agent from AgentType when Agent is valid and unset.
func (s TierPoolSpec) EffectiveOverlay(delta Overlay) Overlay {
	out := s.Route
	if len(s.Route.Env) > 0 {
		out.Env = maps.Clone(s.Route.Env)
	}
	if out.Agent == "" {
		if ag := AgentID(strings.ToLower(strings.TrimSpace(s.AgentType))); ag.Valid() {
			out.Agent = ag
		}
	}
	out.Agent = cmp.Or(delta.Agent, out.Agent)
	// Provider, profile, account, and auth travel together: changing provider/profile clears stale identity selectors.
	if delta.Provider != "" || delta.Profile != "" {
		out.Provider, out.Profile, out.Account, out.Auth = delta.Provider, delta.Profile, "", ""
	}
	out.Account = cmp.Or(delta.Account, out.Account)
	out.Auth = cmp.Or(delta.Auth, out.Auth)
	out.Model = cmp.Or(delta.Model, out.Model)
	out.Runner = cmp.Or(delta.Runner, out.Runner)
	out.Tier = cmp.Or(delta.Tier, out.Tier)
	out.Effort = cmp.Or(delta.Effort, out.Effort)
	out.Pool = cmp.Or(delta.Pool, out.Pool)
	out.Fallback = cmp.Or(delta.Fallback, out.Fallback)
	out.Direct = out.Direct || delta.Direct
	if len(delta.Env) > 0 {
		if out.Env == nil {
			out.Env = make(map[string]string, len(delta.Env))
		}
		maps.Copy(out.Env, delta.Env)
	}
	return out
}

// PoolTopology pairs a middle coordinator tier with a leaf swarm tier and shared depth/cooldown bounds.
type PoolTopology struct {
	Name           string       `json:"name,omitempty"`
	Middle         TierPoolSpec `json:"middle"`
	Leaf           TierPoolSpec `json:"leaf"`
	MaxDepth       int          `json:"max_depth,omitempty"`
	CooldownMillis int          `json:"cooldown_ms,omitempty"`
}

// Valid reports whether both tiers and bounds are valid.
func (p PoolTopology) Valid() bool {
	return p.Middle.Valid() && p.Leaf.Valid() && p.MaxDepth >= 0 && p.CooldownMillis >= 0
}

// Tier returns the spec for role (middle for PoolRoleMiddle, leaf otherwise).
func (p PoolTopology) Tier(role PoolRole) TierPoolSpec {
	if role == PoolRoleMiddle {
		return p.Middle
	}
	return p.Leaf
}

// EffectiveMaxDepth returns MaxDepth when positive, otherwise 3 (root -> lane -> middle -> leaf).
func (p PoolTopology) EffectiveMaxDepth() int {
	if p.MaxDepth > 0 {
		return p.MaxDepth
	}
	return 3
}

// Cooldown returns CooldownMillis as a duration, defaulting to 2 seconds.
func (p PoolTopology) Cooldown() time.Duration {
	if p.CooldownMillis > 0 {
		return time.Duration(p.CooldownMillis) * time.Millisecond
	}
	return 2 * time.Second
}

// Clone returns a deep copy of p.
func (p PoolTopology) Clone() PoolTopology {
	p.Middle = p.Middle.Clone()
	p.Leaf = p.Leaf.Clone()
	return p
}

// PoolCatalog stores named pool topologies (from routing defaults.json) and the default profile name.
type PoolCatalog struct {
	Default  string                  `json:"default,omitempty"`
	Profiles map[string]PoolTopology `json:"profiles,omitempty"`
}

// IsZero reports whether the catalog declares neither a default name nor any profiles.
func (c PoolCatalog) IsZero() bool {
	return strings.TrimSpace(c.Default) == "" && len(c.Profiles) == 0
}

// Lookup finds name (or Default when name is empty) and ensures the returned topology's Name is set.
func (c PoolCatalog) Lookup(name string) (PoolTopology, bool) {
	key := strings.TrimSpace(name)
	if key == "" {
		key = strings.TrimSpace(c.Default)
	}
	if key == "" || len(c.Profiles) == 0 {
		return PoolTopology{}, false
	}
	p, ok := c.Profiles[key]
	if !ok {
		return PoolTopology{}, false
	}
	out := p.Clone()
	if strings.TrimSpace(out.Name) == "" {
		out.Name = key
	}
	return out, true
}

// Active returns the default pool topology when configured.
func (c PoolCatalog) Active() (PoolTopology, bool) { return c.Lookup("") }

// Valid reports whether the catalog is empty or every profile and default reference is valid.
func (c PoolCatalog) Valid() bool {
	if c.IsZero() {
		return true
	}
	for k, p := range c.Profiles {
		if strings.TrimSpace(k) == "" || !p.Valid() {
			return false
		}
	}
	if def := strings.TrimSpace(c.Default); def != "" {
		if _, ok := c.Profiles[def]; !ok {
			return false
		}
	}
	return true
}

// Clone returns a deep copy of the catalog.
func (c PoolCatalog) Clone() PoolCatalog {
	if len(c.Profiles) == 0 {
		return PoolCatalog{Default: c.Default}
	}
	profiles := make(map[string]PoolTopology, len(c.Profiles))
	for k, v := range c.Profiles {
		profiles[k] = v.Clone()
	}
	return PoolCatalog{Default: c.Default, Profiles: profiles}
}
