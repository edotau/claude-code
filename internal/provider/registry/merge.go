package registry

import (
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
)

// mergeProviders replaces default rows by ID, keeps default profiles the overlay omits, then applies inheritance.
func mergeProviders(defaults, overlay []ProviderSpec) map[route.ProviderID]ProviderSpec {
	merged := make(map[route.ProviderID]ProviderSpec, len(defaults)+len(overlay))
	for _, spec := range defaults {
		merged[spec.ID] = spec.Clone()
	}
	for _, spec := range overlay {
		row := spec.Clone()
		if base, ok := merged[spec.ID]; ok {
			row.Profiles = mergeProfiles(base.Profiles, row.Profiles)
			row.Options = mergeOptions(base.Options, row.Options)
		}
		merged[spec.ID] = row
	}
	for id, spec := range merged {
		merged[id] = inherit(spec)
	}
	return merged
}

// mergeProfiles replaces profiles by ID; an overlay removes a default profile by marking it disabled.
func mergeProfiles(base, over map[route.ProfileID]ProfileSpec) map[route.ProfileID]ProfileSpec {
	if len(base) == 0 {
		return over
	}
	out := maps.Clone(base)
	maps.Copy(out, over)
	return out
}

// mergeOptions keeps default option keys the overlay row omits (an import's row predates wire_paths, say).
func mergeOptions(base, over map[string]any) map[string]any {
	if len(base) == 0 {
		return over
	}
	out := maps.Clone(base)
	maps.Copy(out, over)
	return out
}

func inherit(spec ProviderSpec) ProviderSpec {
	for id, profile := range spec.Profiles {
		if profile.BaseURL == "" {
			profile.BaseURL = spec.BaseURL
		}
		if profile.Auth == "" {
			profile.Auth = spec.Auth
		}
		if profile.Billing == "" {
			profile.Billing = spec.Billing
		}
		spec.Profiles[id] = profile
	}
	return spec
}

// DiffOverlay reports each overlay row as added, changed (with the differing fields) or redundant.
func DiffOverlay(defaults, overlay []ProviderSpec) []Drift {
	base := make(map[route.ProviderID]ProviderSpec, len(defaults))
	for _, spec := range defaults {
		base[spec.ID] = spec
	}
	drift := make([]Drift, 0, len(overlay))
	for _, spec := range overlay {
		original, ok := base[spec.ID]
		if !ok {
			drift = append(drift, Drift{Provider: spec.ID, Kind: DriftAdded})
			continue
		}
		fields := changedFields(original, spec)
		kind := DriftChanged
		if len(fields) == 0 {
			kind = DriftRedundant
		}
		drift = append(drift, Drift{Provider: spec.ID, Kind: kind, Fields: fields})
	}
	slices.SortFunc(drift, func(a, b Drift) int { return strings.Compare(string(a.Provider), string(b.Provider)) })
	return drift
}

// changedFields names the JSON keys whose values differ; profiles are listed one by one as "profiles.<id>".
func changedFields(base, over ProviderSpec) []string {
	var fields []string
	add := func(name string, a, b any) {
		if !sameValue(a, b) {
			fields = append(fields, name)
		}
	}
	add("name", base.Name, over.Name)
	add("wire", base.Wire, over.Wire)
	add("surface", base.Surface, over.Surface)
	add("base_url", base.BaseURL, over.BaseURL)
	add("auth", base.Auth, over.Auth)
	add("auth_command", base.AuthCommand, over.AuthCommand)
	add("account_command", base.AccountCommand, over.AccountCommand)
	add("env_key", base.EnvKey, over.EnvKey)
	add("billing", base.Billing, over.Billing)
	add("models", base.Models, over.Models)
	add("disabled", base.Disabled, over.Disabled)
	add("last_resort", base.LastResort, over.LastResort)
	add("options", base.Options, over.Options)
	for _, id := range slices.Sorted(maps.Keys(over.Profiles)) {
		original, ok := base.Profiles[id]
		if !ok || !sameValue(original, over.Profiles[id]) {
			fields = append(fields, "profiles."+string(id))
		}
	}
	return fields
}

// sameValue treats nil and empty slices or maps as equal, as their JSON forms are.
func sameValue(a, b any) bool {
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	if emptyContainer(va) && emptyContainer(vb) {
		return true
	}
	return reflect.DeepEqual(a, b)
}

func emptyContainer(v reflect.Value) bool {
	if !v.IsValid() {
		return true
	}
	if v.Kind() == reflect.Slice || v.Kind() == reflect.Map {
		return v.Len() == 0
	}
	return false
}
