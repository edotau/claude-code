package registry

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/store/vault"
)

// OverlayName is the vault overlay document that holds provider rows.
const OverlayName = "providers"

// document is the on-disk shape; providers may be a list of rows or an object keyed by provider ID.
type document struct {
	Schema    int             `json:"schema"`
	Providers json.RawMessage `json:"providers"`
}

// Load merges the defaults with the overlay; empty defaults use the built-in table, empty overlay means none.
func Load(defaultsJSON, overlayJSON []byte) (*Registry, error) {
	defaults := builtinDefaults()
	if len(bytes.TrimSpace(defaultsJSON)) > 0 {
		decoded, err := decode("defaults", defaultsJSON)
		if err != nil {
			return nil, err
		}
		defaults = decoded
	}
	var overlay []ProviderSpec
	if len(bytes.TrimSpace(overlayJSON)) > 0 {
		decoded, err := decode("overlay", overlayJSON)
		if err != nil {
			return nil, err
		}
		overlay = decoded
	}
	merged := mergeProviders(defaults, overlay)
	return &Registry{providers: merged, drift: DiffOverlay(defaults, overlay), issues: findIssues(merged)}, nil
}

// LoadFromVault reads the "providers" overlay from the vault; a nil store or a missing overlay means none.
func LoadFromVault(defaultsJSON []byte, store *vault.Store) (*Registry, error) {
	if store == nil {
		return Load(defaultsJSON, nil)
	}
	overlay, _, err := store.GetOverlay(OverlayName)
	if err != nil {
		return nil, fmt.Errorf("registry: read overlay %q: %w", OverlayName, err)
	}
	return Load(defaultsJSON, overlay)
}

func decode(label string, raw []byte) ([]ProviderSpec, error) {
	var doc document
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("registry: decode %s: %w", label, err)
	}
	if doc.Schema != 0 && doc.Schema != SchemaVersion {
		return nil, fmt.Errorf("registry: %s schema %d, want %d", label, doc.Schema, SchemaVersion)
	}
	rows, err := decodeRows(doc.Providers)
	if err != nil {
		return nil, fmt.Errorf("registry: decode %s providers: %w", label, err)
	}
	out := make([]ProviderSpec, 0, len(rows))
	seen := map[route.ProviderID]bool{}
	for _, row := range rows {
		if row.ID == "" {
			return nil, fmt.Errorf("registry: %s has a provider row without an id", label)
		}
		if seen[row.ID] {
			return nil, fmt.Errorf("registry: %s lists provider %q twice", label, row.ID)
		}
		seen[row.ID] = true
		out = append(out, normalize(row))
	}
	return out, nil
}

func decodeRows(raw json.RawMessage) ([]ProviderSpec, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	if raw[0] == '[' {
		var rows []ProviderSpec
		err := json.Unmarshal(raw, &rows)
		return rows, err
	}
	if raw[0] != '{' {
		return nil, errors.New("want a list of rows or an object keyed by provider id")
	}
	var keyed map[route.ProviderID]ProviderSpec
	if err := json.Unmarshal(raw, &keyed); err != nil {
		return nil, err
	}
	rows := make([]ProviderSpec, 0, len(keyed))
	for _, id := range slices.Sorted(maps.Keys(keyed)) {
		row := keyed[id]
		if row.ID != "" && row.ID != id {
			return nil, fmt.Errorf("provider key %q holds a row with id %q", id, row.ID)
		}
		row.ID = id
		rows = append(rows, row)
	}
	return rows, nil
}

// normalize stamps each profile with its key and parent; inheritance waits for the merge so overlays can change it.
func normalize(spec ProviderSpec) ProviderSpec {
	spec = spec.Clone()
	for id, profile := range spec.Profiles {
		profile.ID, profile.Provider = id, spec.ID
		spec.Profiles[id] = profile
	}
	return spec
}

// findIssues reports rows a caller may want to fix; unknown values still load so new providers work unchanged.
func findIssues(providers map[route.ProviderID]ProviderSpec) []string {
	var issues []string
	owner := map[route.ProfileID]route.ProviderID{}
	for _, id := range slices.Sorted(maps.Keys(providers)) {
		spec := providers[id]
		issues = append(issues, providerIssues(spec)...)
		for _, profileID := range slices.Sorted(maps.Keys(spec.Profiles)) {
			profile := spec.Profiles[profileID]
			if !profileID.Valid() {
				issues = append(issues, fmt.Sprintf("%s: profile id %q is not filename-safe", id, profileID))
			}
			if profile.Auth != "" && !profile.Auth.Valid() {
				issues = append(issues, fmt.Sprintf("%s: unknown auth %q", profile.Login(), profile.Auth))
			}
			if other, taken := owner[profileID]; taken {
				issues = append(issues, fmt.Sprintf("profile %q is on both %s and %s", profileID, other, id))
			}
			owner[profileID] = id
		}
	}
	return issues
}

func providerIssues(spec ProviderSpec) []string {
	var issues []string
	if !spec.ID.Valid() {
		issues = append(issues, fmt.Sprintf("%s: provider is not in the core catalog", spec.ID))
	}
	if spec.Wire != "" && !spec.Wire.Valid() {
		issues = append(issues, fmt.Sprintf("%s: unknown wire %q", spec.ID, spec.Wire))
	}
	if spec.Surface != "" && !spec.Surface.Valid() {
		issues = append(issues, fmt.Sprintf("%s: unknown surface %q", spec.ID, spec.Surface))
	}
	if spec.Auth != "" && !spec.Auth.Valid() {
		issues = append(issues, fmt.Sprintf("%s: unknown auth %q", spec.ID, spec.Auth))
	}
	if spec.Billing != "" && !spec.Billing.Valid() {
		issues = append(issues, fmt.Sprintf("%s: unknown billing %q", spec.ID, spec.Billing))
	}
	return issues
}

// builtinDefaults is the minimal table used when no defaults document is supplied; it names no profile.
func builtinDefaults() []ProviderSpec {
	return []ProviderSpec{
		{
			ID: route.ProviderAnthropic, Name: "Anthropic", Wire: route.WireAnthropic, Surface: route.SurfaceDirect,
			BaseURL: "https://api.anthropic.com", Auth: reach.AuthKey, EnvKey: "ANTHROPIC_API_KEY",
			Billing: meter.BillingAPI,
		},
		{
			ID: route.ProviderDatabricks, Name: "Databricks", Wire: route.WireOpenAI, Surface: route.SurfaceServing,
			Auth: reach.AuthM2M, Billing: meter.BillingAPI,
		},
		{
			ID: route.ProviderGitHub, Name: "GitHub Copilot", Wire: route.WireOpenAI, Surface: route.SurfaceCLI,
			Auth: reach.AuthCLI, EnvKey: "COPILOT_GITHUB_TOKEN", Billing: meter.BillingSubscription,
			AccountCommand: []string{"gh", "auth", "token", "--user", "{account}"},
			Headers: map[string]string{
				"Copilot-Integration-Id": "copilot-developer-cli", "Editor-Version": "vscode/1.99.0",
			},
			Options: map[string]any{
				"model_version_dots": true,
				"model_wires":        map[string]any{"gpt-": string(route.WireResponses), "grok-": string(route.WireResponses)},
			},
		},
		{
			ID: route.ProviderGoogle, Name: "Google", Wire: route.WireGemini, Surface: route.SurfaceDirect,
			BaseURL: "https://generativelanguage.googleapis.com", Auth: reach.AuthKey, EnvKey: "GEMINI_API_KEY",
			Billing: meter.BillingAPI,
		},
		{
			ID: route.ProviderMagnitude, Name: "Magnitude", Wire: route.WireOpenAI, Surface: route.SurfaceDirect,
			Auth: reach.AuthNone, Billing: meter.BillingFree, LastResort: true,
		},
		{
			ID: route.ProviderOpenAI, Name: "OpenAI", Wire: route.WireResponses, Surface: route.SurfaceDirect,
			BaseURL: "https://api.openai.com/v1", Auth: reach.AuthKey, EnvKey: "OPENAI_API_KEY",
			Billing: meter.BillingAPI,
		},
	}
}
