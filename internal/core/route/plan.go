package route

import (
	"time"

	"github.com/edotau/claude-code/internal/core/status"
)

// RouteRequest captures the inputs to a decision; all route selectors use the shared Overlay schema.
type RouteRequest struct {
	Overlay      Overlay `json:"overlay"`
	Task         string  `json:"task,omitempty"`
	Tools        bool    `json:"tools"`
	PromptTokens int     `json:"prompt_tokens,omitempty"`
	Session      string  `json:"session,omitempty"` // affinity key, not a credential
}

// Hop is one admitted execution target; the slice order in RoutePlan is the dispatch order.
type Hop struct {
	N      int                `json:"n"` // 1-based position in the plan
	Route  Resolved           `json:"route"`
	Role   HopRole            `json:"role"`
	After  []status.ErrorKind `json:"after,omitempty"` // empty means no error-class condition
	Reason string             `json:"reason,omitempty"`
	Trace  []DecisionTrace    `json:"trace,omitempty"`
}

// SkipReason explains a rejected candidate, including candidates dropped before a full route could be resolved.
type SkipReason struct {
	Route  RouteID `json:"route,omitempty"`
	Agent  AgentID `json:"agent,omitempty"`
	Gate   string  `json:"gate"`
	Reason string  `json:"reason"`
}

// DecisionTrace records one planner check in evaluation order; it carries no prompts or credential values.
type DecisionTrace struct {
	Gate   string `json:"gate"`
	Pass   bool   `json:"pass"`
	Reason string `json:"reason,omitempty"`
}

// RoutePlan is the explainable result shared by route previews and dispatch; an empty Hops means no target.
type RoutePlan struct {
	Schema    int          `json:"schema"`
	Request   RouteRequest `json:"request"`
	Hops      []Hop        `json:"hops"`
	Skipped   []SkipReason `json:"skipped,omitempty"`
	Reason    string       `json:"reason,omitempty"`
	DecidedAt time.Time    `json:"decided_at"`
}

// Primary returns the first planned hop without reranking or filtering it.
func (p RoutePlan) Primary() (Hop, bool) {
	if len(p.Hops) == 0 {
		return Hop{}, false
	}
	return p.Hops[0], true
}
