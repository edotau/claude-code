package reach

import (
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
)

// ServedModel records a provider's listing facts; zero token limits mean unknown, not unlimited.
type ServedModel struct {
	ID            route.ModelID `json:"id"`
	Served        route.ModelID `json:"served,omitempty"` // the listing's own spelling when ID was normalized from it
	Task          string        `json:"task,omitempty"`   // the listing's task type, such as "llm/v1/chat"; "" is unknown
	Family        string        `json:"family,omitempty"`
	Wire          route.Wire    `json:"wire"`
	ContextWindow int           `json:"context_window,omitempty"`
	MaxOutput     int           `json:"max_output,omitempty"`
	Reasoning     bool          `json:"reasoning"`
	Ready         bool          `json:"ready"`
	State         string        `json:"state,omitempty"`
}

// Chat reports that the listing does not say the model is something other than a chat model.
func (m ServedModel) Chat() bool {
	return m.Task == "" || strings.Contains(m.Task, "chat")
}

// ReachEntry is one reachable cell; unverified entries remain in the closed inventory.
type ReachEntry struct {
	Agent    route.AgentID    `json:"agent"`
	Provider route.ProviderID `json:"provider"`
	Profile  route.ProfileID  `json:"profile"`
	Auth     AuthKind         `json:"auth,omitempty"`
	Surface  route.Surface    `json:"surface,omitempty"`
	Model    route.ModelID    `json:"model"`
	Wire     route.Wire       `json:"wire"`
	Runner   route.Runner     `json:"runner"`
	Exposure Exposure         `json:"exposure"`
	Verified bool             `json:"verified"`
}

// Clone returns a value copy of e.
func (e ReachEntry) Clone() ReachEntry { return e }

// RouteID derives the coordinate key; several wire/runner cells may share that key.
func (e ReachEntry) RouteID() route.RouteID {
	return e.Provider.Login(e.Profile).Route(e.Agent, e.Model)
}

// UnavailableReason explains a missing cell; unspecified coordinates denote a broader login or agent failure.
type UnavailableReason struct {
	Agent    route.AgentID    `json:"agent,omitempty"`
	Provider route.ProviderID `json:"provider,omitempty"`
	Profile  route.ProfileID  `json:"profile,omitempty"`
	Model    route.ModelID    `json:"model,omitempty"`
	Reason   string           `json:"reason"`
}

// Inventory is a derived snapshot, not another health store; its Entries alone define membership.
type Inventory struct {
	Schema      int                             `json:"schema"`
	GeneratedAt time.Time                       `json:"generated_at"`
	Logins      map[route.LoginID]LoginState    `json:"logins"`
	Served      map[route.LoginID][]ServedModel `json:"served"`
	Entries     []ReachEntry                    `json:"entries"`
	Unavailable []UnavailableReason             `json:"unavailable,omitempty"`
}

// HasRoute checks exact coordinates, without hiding unverified entries or synthesizing routes from login state.
func (i Inventory) HasRoute(agent route.AgentID, provider route.ProviderID, profile route.ProfileID, model route.ModelID) bool {
	if !agent.Valid() || !provider.Valid() || !profile.Valid() || !model.Valid() {
		return false
	}
	_, ok := i.Lookup(provider.Login(profile).Route(agent, model))
	return ok
}

// Lookup returns the first matching cell in inventory order; it makes no wire/runner choice or fresh health check.
func (i Inventory) Lookup(id route.RouteID) (ReachEntry, bool) {
	if !id.Valid() {
		return ReachEntry{}, false
	}
	agent, login, model := id.Agent(), id.Login(), id.Model()
	provider, profile := login.Provider(), login.Profile()
	for _, entry := range i.Entries {
		if entry.Agent == agent && entry.Provider == provider && entry.Profile == profile && entry.Model == model {
			return entry, true
		}
	}
	return ReachEntry{}, false
}
