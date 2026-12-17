package route

import (
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
)

// RouteRequest captures a decision's inputs on the shared Overlay schema; Session is an affinity key.
type RouteRequest struct {
	Overlay      Overlay `json:"overlay"`
	Task         string  `json:"task,omitempty"`
	Tools        bool    `json:"tools"`
	PromptTokens int     `json:"prompt_tokens,omitempty"`
	Session      string  `json:"session,omitempty"`
}

// Hop is one admitted target; N is its 1-based dispatch position and an empty After has no error-class condition.
type Hop struct {
	N      int                `json:"n"`
	Route  Resolved           `json:"route,omitzero"`
	ID     RouteID            `json:"id,omitempty"`
	Auth   string             `json:"auth,omitempty"`
	Role   HopRole            `json:"role"`
	After  []status.ErrorKind `json:"after,omitempty"`
	Reason string             `json:"reason,omitempty"`
	Trace  []DecisionTrace    `json:"trace,omitempty"`
}

// Label is "<provider>·<profile> <model>" and any auth, from the stored ID or else the full Route.
func (h Hop) Label() string {
	if h.ID != "" {
		return strings.TrimSpace(string(h.ID.Login()) + " " + string(h.ID.Model()) + " " + h.Auth)
	}
	r := h.Route
	return strings.TrimSpace(string(r.Provider) + "·" + string(r.Profile) + " " + r.DisplayModel() + " " + r.Auth)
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
