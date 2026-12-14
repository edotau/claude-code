package capability

import "github.com/edotau/claude-code/internal/core/route"

// Set is a capability catalog in declaration order; loading and overlay replacement live outside core.
type Set struct {
	Schema int          `json:"schema"`
	Items  []Capability `json:"items"`
}

// ByID returns the first exact match, including disabled declarations so callers can explain their state.
func (s Set) ByID(id string) (Capability, bool) {
	for i := range s.Items {
		if s.Items[i].ID == id {
			return s.Items[i], true
		}
	}
	return Capability{}, false
}

// For returns enabled matching items in declaration order; the result's outer slice does not alias Items.
func (s Set) For(agent route.AgentID, runner route.Runner) []Capability {
	var items []Capability
	for i := range s.Items {
		if !s.Items[i].AppliesTo(agent, runner) {
			continue
		}
		if items == nil {
			items = make([]Capability, 0, len(s.Items)-i)
		}
		items = append(items, s.Items[i])
	}
	return items
}
