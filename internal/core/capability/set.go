package capability

import "github.com/edotau/claude-code/internal/core/route"

// Set is a capability catalog in declaration order; loading and overlay replacement live outside core.
type Set struct {
	Schema int          `json:"schema"`
	Items  []Capability `json:"items"`
}

// ByID returns the first exact match, including disabled declarations so callers can explain their state.
func (s Set) ByID(id string) (Capability, bool) {
	for _, item := range s.Items {
		if item.ID == id {
			return item, true
		}
	}
	return Capability{}, false
}

// For returns enabled matching items in declaration order; the result's outer slice does not alias Items.
func (s Set) For(agent route.AgentID, runner route.Runner) []Capability {
	var items []Capability
	for _, item := range s.Items {
		if item.AppliesTo(agent, runner) {
			items = append(items, item)
		}
	}
	return items
}
