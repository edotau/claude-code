// Package pipeline is the typed stage order one lane runs: schema, validation and a handler-injected runner.
package pipeline

import "github.com/edotau/claude-code/internal/routing/agentconfig"

// Pipeline is one lane's ordered stages; every route key lives in agentconfig.Overlay (R36: no third schema).
type Pipeline struct {
	ID      string              `json:"id"`
	Title   string              `json:"title,omitempty"`
	Plan    string              `json:"plan,omitempty"`
	Lane    string              `json:"lane,omitempty"`
	BaseRef string              `json:"baseRef,omitempty"`
	After   []string            `json:"after,omitempty"`
	Owns    []string            `json:"owns,omitempty"`
	Overlay agentconfig.Overlay `json:"overlay,omitzero"`
	Stages  []Stage             `json:"stages"`
}

// Stage is one step: exactly one of Skill (an agent skill) or Builtin (a named Go handler such as "gate.static").
type Stage struct {
	ID       string                `json:"id"`
	Skill    string                `json:"skill,omitempty"`
	Builtin  string                `json:"builtin,omitempty"`
	Prompt   string                `json:"prompt,omitempty"`
	ReadOnly bool                  `json:"readOnly,omitempty"` // pins base..<headSHA>; required with FanOut
	Overlay  agentconfig.Overlay   `json:"overlay,omitzero"`
	Routes   []agentconfig.Overlay `json:"routes,omitempty"` // ordered fallback deltas; excludes FanOut
	FanOut   []Dispatch            `json:"fanOut,omitempty"` // parallel read-only dispatches; excludes Routes
	OnFail   *RepairLoop           `json:"onFail,omitempty"`
}

// Dispatch is one fan-out dispatch with its own ordered fallback route deltas.
type Dispatch struct {
	ID     string                `json:"id"`
	Focus  string                `json:"focus,omitempty"`
	Routes []agentconfig.Overlay `json:"routes"`
}

// RepairLoop re-runs its parent stage up to MaxRounds check rounds, running Repair between failed rounds.
type RepairLoop struct {
	MaxRounds int   `json:"maxRounds"`
	Repair    Stage `json:"repair"` // never carries its own OnFail: the loop does not nest
}

// ResolvedDispatch is a fan-out dispatch whose Routes are full effective overlays, not deltas.
type ResolvedDispatch struct {
	ID     string
	Focus  string
	Routes []agentconfig.Overlay
}
