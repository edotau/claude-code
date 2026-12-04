package subagents

import "github.com/edotau/claude-code/internal/core/route"

// Ability names a feature whose implementation can be selected independently of the agent.
type Ability string

// Abilities shared by the harness and agent drivers.
const (
	AbilityFanOut   Ability = "fan_out"
	AbilityCodeMode Ability = "code_mode"
	AbilityCodeOnly Ability = "code_only"
)

// IsValid reports a defined ability.
func (a Ability) IsValid() bool {
	return a == AbilityFanOut || a == AbilityCodeMode || a == AbilityCodeOnly
}

// Via selects the harness, the dispatch agent's native implementation, or a named route.AgentID.
type Via string

// Implementation selectors; an omitted request defaults to the harness at binding time.
const (
	ViaHarness Via = "harness"
	ViaNative  Via = "native"
	ViaPi      Via = "pi"
)

// IsValid reports an explicit implementation selector (harness, native, pi, or a named agent).
func (v Via) IsValid() bool {
	return v == ViaHarness || v == ViaNative || v == ViaPi || route.AgentID(v).Valid()
}

// SwitchKind names how a driver applies a native feature to one launch.
type SwitchKind string

// Native feature switch mechanisms.
const (
	SwitchEnv         SwitchKind = "env"
	SwitchSettingsEnv SwitchKind = "settings_env"
	SwitchConfigKey   SwitchKind = "config_key"
	SwitchRPC         SwitchKind = "rpc"
	SwitchTool        SwitchKind = "tool"
	SwitchExtension   SwitchKind = "extension"
)

// IsValid reports a defined switch mechanism.
func (k SwitchKind) IsValid() bool {
	switch k {
	case SwitchEnv, SwitchSettingsEnv, SwitchConfigKey, SwitchRPC, SwitchTool, SwitchExtension:
		return true
	}
	return false
}

// Switch is a non-secret native feature setting, not a credential or an environment snapshot.
type Switch struct {
	Kind  SwitchKind `json:"kind"`
	Name  string     `json:"name"`
	Value string     `json:"value"`
}

// AbilityRow describes one driver's native feature, not a promise that it fits every route.
type AbilityRow struct {
	Ability    Ability        `json:"ability"`
	Switch     Switch         `json:"switch"`
	DirectOnly bool           `json:"direct_only"`
	Runners    []route.Runner `json:"runners"`
	Verified   bool           `json:"verified"` // live-checked; unverified rows are visible but not bound
}

// AbilityPlan records the binding decision; unapplied abilities explain why without refusing the dispatch.
type AbilityPlan struct {
	Ability Ability       `json:"ability"`
	Asked   Via           `json:"asked"`
	Used    Via           `json:"used"`
	Agent   route.AgentID `json:"agent,omitempty"`
	Switch  *Switch       `json:"switch,omitempty"` // absent for harness implementations
	Applied bool          `json:"applied"`
	Reason  string        `json:"reason,omitempty"`
}
