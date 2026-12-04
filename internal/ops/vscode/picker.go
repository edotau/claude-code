package vscode

import (
	"cmp"
	"slices"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
)

// PickerEntry retains identity and known limits, not credentials, agent execution details or guessed capabilities.
type PickerEntry struct {
	Model           route.ModelID    `json:"id"`
	Name            string           `json:"name"`
	Provider        route.ProviderID `json:"provider"`
	Profile         route.ProfileID  `json:"profile"`
	Wire            route.Wire       `json:"wire"`
	ContextWindow   int              `json:"contextWindow,omitempty"`
	MaxOutputTokens int              `json:"maxOutputTokens,omitempty"`
}

// BuildPicker consumes the snapshot produced by provider/inventory.Build; membership comes only from Entries.
func BuildPicker(inv reach.Inventory) []PickerEntry {
	type identity struct {
		provider route.ProviderID
		profile  route.ProfileID
		model    route.ModelID
		wire     route.Wire
	}
	seen := make(map[identity]bool)
	out := make([]PickerEntry, 0, len(inv.Entries))
	for _, e := range inv.Entries {
		key := identity{e.Provider, e.Profile, e.Model, e.Wire}
		if seen[key] {
			continue
		}
		seen[key] = true
		item := PickerEntry{Model: e.Model, Name: string(e.Model), Provider: e.Provider, Profile: e.Profile, Wire: e.Wire}
		for _, served := range inv.Served[e.Provider.Login(e.Profile)] {
			if served.ID == e.Model && served.Wire == e.Wire {
				item.ContextWindow, item.MaxOutputTokens = served.ContextWindow, served.MaxOutput
				break
			}
		}
		out = append(out, item)
	}
	slices.SortFunc(out, func(a, b PickerEntry) int {
		return cmp.Or(cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.Profile, b.Profile),
			cmp.Compare(a.Model, b.Model), cmp.Compare(a.Wire, b.Wire))
	})
	return out
}
