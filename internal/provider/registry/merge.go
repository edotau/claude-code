package registry

import (
	"cmp"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
)

// mergeProviders replaces default rows by ID, preserves default specs an overlay omits, then applies inheritance.
func mergeProviders(defaults, overlay []ProviderSpec) map[route.ProviderID]ProviderSpec {
	merged := make(map[route.ProviderID]ProviderSpec, len(defaults)+len(overlay))
	for _, spec := range defaults {
		merged[spec.ID] = spec.Clone()
	}
	for _, spec := range overlay {
		row := spec.Clone()
		if base, ok := merged[spec.ID]; ok {
			row = mergeOverDefault(base, row)
		}
		merged[spec.ID] = row
	}
	for id, spec := range merged {
		merged[id] = inherit(spec)
	}
	return merged
}

func mergeOverDefault(base, row ProviderSpec) ProviderSpec {
	row.Profiles = mergeKeys(base.Profiles, row.Profiles)
	row.Options = mergeKeys(base.Options, row.Options)
	row.Headers = mergeKeys(base.Headers, row.Headers)
	row.Endpoint = base.Endpoint.Merge(row.Endpoint)
	row.GatewayEndpoint = base.GatewayEndpoint.Merge(row.GatewayEndpoint)
	row.AuthSpec = base.AuthSpec.Merge(row.AuthSpec)
	row.ModelNaming = base.ModelNaming.Merge(row.ModelNaming)
	row.ModelAliases = mergeKeys(base.ModelAliases, row.ModelAliases)
	row.AgentBindings = mergeBindings(base.AgentBindings, row.AgentBindings)
	if len(row.Pools) == 0 {
		row.Pools = slices.Clone(base.Pools)
	}
	row = syncProviderFields(row)
	return row
}

func mergeBindings(
	base, over map[route.AgentID]route.AgentBindingSpec,
) map[route.AgentID]route.AgentBindingSpec {
	if len(base) == 0 && len(over) == 0 {
		return nil
	}
	out := make(map[route.AgentID]route.AgentBindingSpec, max(len(base), len(over)))
	for id, b := range base {
		if _, ok := over[id]; !ok {
			out[id] = b.Clone()
		}
	}
	for id, b := range over {
		if prev, ok := base[id]; ok {
			out[id] = prev.Merge(b)
		} else {
			out[id] = b.Clone()
		}
	}
	return out
}

// mergeKeys keeps default keys an overlay row omits (an import predates wire_paths); a disabled profile removes one.
func mergeKeys[K comparable, V any](base, over map[K]V) map[K]V {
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
			if profile.Auth == "" && spec.ID == route.ProviderGoogle && profile.AuthSpec.Kind == "" {
				profile.Auth = reach.AuthKey
			}
		}
		if profile.Billing == "" {
			profile.Billing = spec.Billing
		}
		if len(profile.Pools) == 0 {
			profile.Pools = slices.Clone(spec.Pools)
		}
		provBase := cmp.Or(spec.Endpoint.BaseURL, spec.BaseURL)
		profBase := cmp.Or(profile.Endpoint.BaseURL, profile.BaseURL)
		if profBase != "" && bareHost(profBase) && strings.Contains(provBase, "{host}") {
			profile.Endpoint.Host = cmp.Or(profile.Endpoint.Host, profile.WorkspaceHost, stripScheme(strings.TrimRight(profBase, "/")))
			profile.Endpoint.BaseURL, profile.BaseURL = "", ""
		}
		profile.Endpoint = spec.Endpoint.Merge(profile.Endpoint)
		profile.AuthSpec = spec.AuthSpec.Merge(profile.AuthSpec)
		profile = syncProfileFields(profile)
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
	add("pools", base.Pools, over.Pools)
	add("wire", base.Wire, over.Wire)
	add("surface", base.Surface, over.Surface)
	add("gateway_endpoint", base.GatewayEndpoint, over.GatewayEndpoint)
	add("model_aliases", base.ModelAliases, over.ModelAliases)
	add("base_url", base.BaseURL, over.BaseURL)
	add("auth", base.Auth, over.Auth)
	add("auth_command", base.AuthCommand, over.AuthCommand)
	add("account_command", base.AccountCommand, over.AccountCommand)
	add("headers", base.Headers, over.Headers)
	add("env_key", base.EnvKey, over.EnvKey)
	add("billing", base.Billing, over.Billing)
	add("endpoint", endpointExtra(base.Endpoint), endpointExtra(over.Endpoint))
	add("model_naming", base.ModelNaming, over.ModelNaming)
	add("agents", base.AgentBindings, over.AgentBindings)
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

// endpointExtra strips BaseURL and HeadersAdd (already tracked as base_url and headers) to avoid duplicate drift keys.
func endpointExtra(e route.EndpointSpec) route.EndpointSpec {
	e.BaseURL = ""
	e.HeadersAdd = nil
	return e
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
