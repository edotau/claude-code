package registry

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"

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

// canonicalDocument is the fixed-key provider document shape used to generate providers.schema.json.
type canonicalDocument struct {
	Schema    int                                `json:"schema"`
	Providers map[route.ProviderID]canonicalProv `json:"providers"`
}

type canonicalProv struct {
	ID              route.ProviderID                         `json:"id"`
	Name            string                                   `json:"name,omitempty"`
	Pools           []route.Pool                             `json:"pools,omitempty"`
	Surface         route.Surface                            `json:"surface,omitempty"`
	Wire            route.Wire                               `json:"wire,omitempty"`
	Endpoint        route.EndpointSpec                       `json:"endpoint,omitzero"`
	GatewayEndpoint route.EndpointSpec                       `json:"gateway_endpoint,omitzero"`
	Auth            route.AuthSpec                           `json:"auth,omitzero"`
	Billing         meter.Billing                            `json:"billing,omitempty"`
	ModelNaming     route.ModelNamingSpec                    `json:"model_naming,omitzero"`
	ModelAliases    map[route.ModelID]route.ModelID          `json:"model_aliases,omitempty"`
	LastResort      bool                                     `json:"last_resort,omitempty"`
	Disabled        bool                                     `json:"disabled,omitempty"`
	Models          []string                                 `json:"models,omitempty"`
	Agents          map[route.AgentID]route.AgentBindingSpec `json:"agents,omitempty"`
	Profiles        map[route.ProfileID]canonicalProfile     `json:"profiles,omitempty"`
	Options         map[string]any                           `json:"options,omitempty"`
}

type canonicalProfile struct {
	ID          route.ProfileID                          `json:"id,omitempty"`
	Provider    route.ProviderID                         `json:"provider,omitempty"`
	Account     string                                   `json:"account,omitempty"`
	Pools       []route.Pool                             `json:"pools,omitempty"`
	Surface     route.Surface                            `json:"surface,omitempty"`
	Endpoint    route.EndpointSpec                       `json:"endpoint,omitzero"`
	Auth        route.AuthSpec                           `json:"auth,omitzero"`
	ModelNaming route.ModelNamingSpec                    `json:"model_naming,omitzero"`
	Billing     meter.Billing                            `json:"billing,omitempty"`
	Disabled    bool                                     `json:"disabled,omitempty"`
	Models      []string                                 `json:"models,omitempty"`
	Agents      map[route.AgentID]route.AgentBindingSpec `json:"agents,omitempty"`
	Options     map[string]any                           `json:"options,omitempty"`
}

// Normalize returns a cloned provider row with legacy flat fields synced into typed specs.
func Normalize(spec ProviderSpec) ProviderSpec { return normalize(spec) }

// ParseOverlay decodes a stored providers overlay (keyed or list, flat or v2 structured) without merging defaults.
func ParseOverlay(raw []byte) (map[route.ProviderID]ProviderSpec, error) {
	out := map[route.ProviderID]ProviderSpec{}
	if len(bytes.TrimSpace(raw)) == 0 {
		return out, nil
	}
	list, err := decode("overlay", raw)
	if err != nil {
		return nil, err
	}
	for _, row := range list {
		out[row.ID] = row
	}
	return out, nil
}

// MarshalOverlay encodes provider rows into the canonical document matching providers.schema.json.
func MarshalOverlay(rows map[route.ProviderID]ProviderSpec) ([]byte, error) {
	out := make(map[route.ProviderID]canonicalProv, len(rows))
	for _, id := range slices.Sorted(maps.Keys(rows)) {
		row := rows[id]
		row.ID = id
		out[id] = toCanonicalProv(normalize(row))
	}
	data, err := json.MarshalIndent(canonicalDocument{Schema: SchemaVersion, Providers: out}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("registry: encode providers overlay: %w", err)
	}
	return append(data, '\n'), nil
}

func toCanonicalProv(s ProviderSpec) canonicalProv {
	var profs map[route.ProfileID]canonicalProfile
	if len(s.Profiles) > 0 {
		profs = make(map[route.ProfileID]canonicalProfile, len(s.Profiles))
		for id, p := range s.Profiles {
			profs[id] = toCanonicalProfile(p)
		}
	}
	return canonicalProv{
		ID: s.ID, Name: s.Name, Pools: slices.Clone(s.Pools), Surface: s.Surface, Wire: s.Wire,
		Endpoint: s.Endpoint.Clone(), GatewayEndpoint: s.GatewayEndpoint.Clone(), Auth: s.AuthSpec.Clone(), Billing: s.Billing,
		ModelNaming: s.ModelNaming.Clone(), ModelAliases: maps.Clone(s.ModelAliases), LastResort: s.LastResort, Disabled: s.Disabled,
		Models: slices.Clone(s.Models), Agents: cloneBindings(s.AgentBindings), Profiles: profs,
		Options: cloneOptions(s.Options),
	}
}

func toCanonicalProfile(p ProfileSpec) canonicalProfile {
	bindings := cloneBindings(p.AgentBindings)
	if len(bindings) == 0 && len(p.Agents) > 0 {
		bindings = make(map[route.AgentID]route.AgentBindingSpec, len(p.Agents))
		for _, a := range p.Agents {
			bindings[a] = route.AgentBindingSpec{
				Agent:   a,
				Runners: route.RunnersSpec{Allowed: slices.Clone(p.Runners)},
			}
		}
	}
	return canonicalProfile{
		ID: p.ID, Provider: p.Provider, Account: p.Account, Pools: slices.Clone(p.Pools),
		Surface: p.Surface, Endpoint: p.Endpoint.Clone(), Auth: p.AuthSpec.Clone(),
		ModelNaming: p.ModelNaming.Clone(), Billing: p.Billing,
		Disabled: p.Disabled, Models: slices.Clone(p.Models), Agents: bindings, Options: cloneOptions(p.Options),
	}
}

// SchemaJSON renders the JSON Schema for canonical provider documents via google/jsonschema-go.
func SchemaJSON() ([]byte, error) {
	s, err := jsonschema.For[canonicalDocument](nil)
	if err != nil {
		return nil, fmt.Errorf("registry: build schema: %w", err)
	}
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("registry: marshal schema: %w", err)
	}
	return append(raw, '\n'), nil
}

// Load merges the defaults with the overlay; empty defaults use the built-in table, empty overlay means none.
func Load(defaultsJSON, overlayJSON []byte) (*Registry, error) {
	defaults := builtinDefaults()
	if len(bytes.TrimSpace(defaultsJSON)) > 0 {
		decoded, err := decodeDefaults(defaultsJSON)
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

// defaultsCache keeps the last decoded defaults document, which every Load reads without changing.
var defaultsCache struct {
	mu   sync.Mutex
	raw  []byte
	rows []ProviderSpec
}

// decodeDefaults decodes the defaults document once per distinct content; callers must treat the rows as read-only.
func decodeDefaults(raw []byte) ([]ProviderSpec, error) {
	defaultsCache.mu.Lock()
	defer defaultsCache.mu.Unlock()
	if defaultsCache.rows != nil && bytes.Equal(defaultsCache.raw, raw) {
		return defaultsCache.rows, nil
	}
	rows, err := decode("defaults", raw)
	if err != nil {
		return nil, err
	}
	defaultsCache.raw, defaultsCache.rows = bytes.Clone(raw), rows
	return rows, nil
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
	if err := unmarshalStrict(raw, &doc); err != nil {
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
		var wire []wireProvider
		if err := unmarshalStrict(raw, &wire); err != nil {
			return nil, err
		}
		return convertWireRows(wire)
	}
	if raw[0] != '{' {
		return nil, errors.New("want a list of rows or an object keyed by provider id")
	}
	var keyed map[route.ProviderID]wireProvider
	if err := unmarshalStrict(raw, &keyed); err != nil {
		return nil, err
	}
	rows := make([]ProviderSpec, 0, len(keyed))
	for _, id := range slices.Sorted(maps.Keys(keyed)) {
		spec, err := keyed[id].toSpec()
		if err != nil {
			return nil, fmt.Errorf("provider %q: %w", id, err)
		}
		if spec.ID != "" && spec.ID != id {
			return nil, fmt.Errorf("provider key %q holds a row with id %q", id, spec.ID)
		}
		spec.ID = id
		rows = append(rows, spec)
	}
	return rows, nil
}

func convertWireRows(wire []wireProvider) ([]ProviderSpec, error) {
	out := make([]ProviderSpec, 0, len(wire))
	for _, w := range wire {
		spec, err := w.toSpec()
		if err != nil {
			return nil, err
		}
		out = append(out, spec)
	}
	return out, nil
}

type wireAuthSpec struct {
	Kind            string                   `json:"kind,omitempty"`
	Header          string                   `json:"header,omitempty"`
	Prefix          string                   `json:"prefix,omitempty"`
	EnvKey          string                   `json:"env_key,omitempty"`
	SecretRef       string                   `json:"secret_ref,omitempty"`
	ClientIDRef     string                   `json:"client_id_ref,omitempty"`
	ClientSecretRef string                   `json:"client_secret_ref,omitempty"`
	AuthCommand     []string                 `json:"auth_command,omitempty"`
	AccountCommand  []string                 `json:"account_command,omitempty"`
	M2M             *route.M2MCredentialSpec `json:"m2m,omitempty"`
	U2M             *route.U2MCredentialSpec `json:"u2m,omitempty"`
	PAT             *route.PATCredentialSpec `json:"pat,omitempty"`
}

func (w wireAuthSpec) toAuthSpec() route.AuthSpec {
	return (route.AuthSpec{
		Kind:            w.Kind,
		Header:          w.Header,
		Prefix:          w.Prefix,
		SecretRef:       cmp.Or(w.SecretRef, w.EnvKey),
		ClientIDRef:     w.ClientIDRef,
		ClientSecretRef: w.ClientSecretRef,
		AuthCommand:     w.AuthCommand,
		AccountCommand:  w.AccountCommand,
		M2M:             w.M2M,
		U2M:             w.U2M,
		PAT:             w.PAT,
	}).Clone()
}

type wireProvider struct {
	ID              route.ProviderID                         `json:"id"`
	Name            string                                   `json:"name"`
	Pools           []route.Pool                             `json:"pools"`
	Wire            route.Wire                               `json:"wire"`
	Surface         route.Surface                            `json:"surface"`
	Endpoint        route.EndpointSpec                       `json:"endpoint"`
	GatewayEndpoint route.EndpointSpec                       `json:"gateway_endpoint"`
	Auth            json.RawMessage                          `json:"auth"`
	AuthSpec        wireAuthSpec                             `json:"auth_spec"`
	ModelNaming     route.ModelNamingSpec                    `json:"model_naming"`
	ModelAliases    map[route.ModelID]route.ModelID          `json:"model_aliases"`
	Agents          map[route.AgentID]route.AgentBindingSpec `json:"agents"`
	BaseURL         string                                   `json:"base_url"`
	AuthCommand     []string                                 `json:"auth_command"`
	AccountCommand  []string                                 `json:"account_command"`
	Headers         map[string]string                        `json:"headers"`
	EnvKey          string                                   `json:"env_key"`
	Billing         meter.Billing                            `json:"billing"`
	Profiles        map[route.ProfileID]wireProfile          `json:"profiles"`
	Models          []string                                 `json:"models"`
	Disabled        bool                                     `json:"disabled"`
	LastResort      bool                                     `json:"last_resort"`
	Options         map[string]any                           `json:"options"`
}

type wireProfile struct {
	ID               route.ProfileID                          `json:"id"`
	Provider         route.ProviderID                         `json:"provider"`
	Pools            []route.Pool                             `json:"pools"`
	Surface          route.Surface                            `json:"surface"`
	Endpoint         route.EndpointSpec                       `json:"endpoint"`
	Auth             json.RawMessage                          `json:"auth"`
	AuthSpec         wireAuthSpec                             `json:"auth_spec"`
	ModelNaming      route.ModelNamingSpec                    `json:"model_naming"`
	BaseURL          string                                   `json:"base_url"`
	Billing          meter.Billing                            `json:"billing"`
	SecretName       string                                   `json:"secret_name"`
	ClientIDSecret   string                                   `json:"client_id_secret"`
	ClientSecretName string                                   `json:"client_secret_name"`
	WorkspaceHost    string                                   `json:"workspace_host"`
	Account          string                                   `json:"account"`
	Models           []string                                 `json:"models"`
	Agents           json.RawMessage                          `json:"agents"`
	AgentBindings    map[route.AgentID]route.AgentBindingSpec `json:"agent_bindings"`
	Runners          []route.Runner                           `json:"runners"`
	Disabled         bool                                     `json:"disabled"`
	Options          map[string]any                           `json:"options"`
}

func (w wireProvider) toSpec() (ProviderSpec, error) {
	authKind, authSpec, err := decodeAuthField(w.Auth, w.AuthSpec)
	if err != nil {
		return ProviderSpec{}, err
	}
	spec := ProviderSpec{
		ID: w.ID, Name: w.Name, Pools: w.Pools, Wire: w.Wire, Surface: w.Surface,
		Endpoint: w.Endpoint, GatewayEndpoint: w.GatewayEndpoint, AuthSpec: authSpec, ModelNaming: w.ModelNaming,
		ModelAliases: w.ModelAliases, AgentBindings: w.Agents,
		BaseURL: w.BaseURL, Auth: authKind, AuthCommand: w.AuthCommand, AccountCommand: w.AccountCommand,
		Headers: w.Headers, EnvKey: w.EnvKey, Billing: w.Billing, Models: w.Models,
		Disabled: w.Disabled, LastResort: w.LastResort, Options: w.Options,
	}
	if len(w.Profiles) > 0 {
		spec.Profiles = make(map[route.ProfileID]ProfileSpec, len(w.Profiles))
		for id, wp := range w.Profiles {
			prof, err := wp.toSpec()
			if err != nil {
				return ProviderSpec{}, fmt.Errorf("profile %q: %w", id, err)
			}
			spec.Profiles[id] = prof
		}
	}
	return spec, nil
}

func (w wireProfile) toSpec() (ProfileSpec, error) {
	authKind, authSpec, err := decodeAuthField(w.Auth, w.AuthSpec)
	if err != nil {
		return ProfileSpec{}, err
	}
	agentsList, bindings, err := decodeProfileAgents(w.Agents, w.AgentBindings)
	if err != nil {
		return ProfileSpec{}, err
	}
	return ProfileSpec{
		ID: w.ID, Provider: w.Provider, Pools: w.Pools, Surface: w.Surface, Endpoint: w.Endpoint,
		AuthSpec: authSpec, ModelNaming: w.ModelNaming, AgentBindings: bindings, BaseURL: w.BaseURL,
		Auth: authKind, Billing: w.Billing, SecretName: w.SecretName, ClientIDSecret: w.ClientIDSecret,
		ClientSecretName: w.ClientSecretName, WorkspaceHost: w.WorkspaceHost, Account: w.Account,
		Models: w.Models, Agents: agentsList, Runners: w.Runners, Disabled: w.Disabled, Options: w.Options,
	}, nil
}

func decodeAuthField(raw json.RawMessage, extra wireAuthSpec) (reach.AuthKind, route.AuthSpec, error) {
	ex := extra.toAuthSpec()
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return reach.AuthKind(ex.Kind), ex, nil
	}
	if raw[0] == '"' {
		var kind reach.AuthKind
		if err := json.Unmarshal(raw, &kind); err != nil {
			return "", route.AuthSpec{}, fmt.Errorf("auth: %w", err)
		}
		ex.Kind = cmp.Or(ex.Kind, string(kind))
		return kind, ex, nil
	}
	if raw[0] == '{' {
		var spec wireAuthSpec
		if err := unmarshalStrict(raw, &spec); err != nil {
			return "", route.AuthSpec{}, fmt.Errorf("auth: %w", err)
		}
		merged := spec.toAuthSpec().Merge(ex)
		return reach.AuthKind(merged.Kind), merged, nil
	}
	return "", route.AuthSpec{}, errors.New("auth must be a string or auth object")
}

func decodeProfileAgents(
	raw json.RawMessage, extra map[route.AgentID]route.AgentBindingSpec,
) ([]route.AgentID, map[route.AgentID]route.AgentBindingSpec, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, extra, nil
	}
	if raw[0] == '[' {
		var list []route.AgentID
		if err := unmarshalStrict(raw, &list); err != nil {
			return nil, nil, fmt.Errorf("agents: %w", err)
		}
		return list, extra, nil
	}
	if raw[0] == '{' {
		var m map[route.AgentID]route.AgentBindingSpec
		if err := unmarshalStrict(raw, &m); err != nil {
			return nil, nil, fmt.Errorf("agents: %w", err)
		}
		maps.Copy(m, extra)
		return nil, m, nil
	}
	return nil, nil, errors.New("agents must be a list or agent-binding map")
}

func unmarshalStrict(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("unexpected trailing JSON content")
		}
		return fmt.Errorf("unexpected trailing JSON content: %w", err)
	}
	return nil
}

// normalize stamps each profile with its key/parent and syncs uniform structs with legacy flat fields.
func normalize(spec ProviderSpec) ProviderSpec {
	spec = spec.Clone()
	spec = syncProviderFields(spec)
	for id, profile := range spec.Profiles {
		profile.ID, profile.Provider = id, spec.ID
		spec.Profiles[id] = syncProfileFields(profile)
	}
	return spec
}

func syncProviderFields(spec ProviderSpec) ProviderSpec {
	spec.Endpoint.BaseURL = cmp.Or(spec.Endpoint.BaseURL, spec.BaseURL)
	spec.BaseURL = cmp.Or(spec.BaseURL, spec.Endpoint.BaseURL)
	if len(spec.Endpoint.HeadersAdd) == 0 && len(spec.Headers) > 0 {
		spec.Endpoint.HeadersAdd = maps.Clone(spec.Headers)
	}
	if len(spec.Headers) == 0 && len(spec.Endpoint.HeadersAdd) > 0 {
		spec.Headers = maps.Clone(spec.Endpoint.HeadersAdd)
	}
	if len(spec.Endpoint.WirePaths) == 0 {
		spec.Endpoint.WirePaths = optionsWirePaths(spec.Options)
	}
	spec.ModelNaming = spec.EffectiveModelNaming()
	spec.AuthSpec.Kind = cmp.Or(spec.AuthSpec.Kind, string(spec.Auth))
	spec.Auth = cmp.Or(spec.Auth, reach.AuthKind(spec.AuthSpec.Kind))
	spec.AuthSpec.SecretRef = cmp.Or(spec.AuthSpec.SecretRef, spec.EnvKey)
	spec.EnvKey = cmp.Or(spec.EnvKey, spec.AuthSpec.SecretRef)
	if len(spec.AuthSpec.AuthCommand) == 0 {
		spec.AuthSpec.AuthCommand = slices.Clone(spec.AuthCommand)
	} else if len(spec.AuthCommand) == 0 {
		spec.AuthCommand = slices.Clone(spec.AuthSpec.AuthCommand)
	}
	if len(spec.AuthSpec.AccountCommand) == 0 {
		spec.AuthSpec.AccountCommand = slices.Clone(spec.AccountCommand)
	} else if len(spec.AccountCommand) == 0 {
		spec.AccountCommand = slices.Clone(spec.AuthSpec.AccountCommand)
	}
	return spec
}

func syncProfileFields(p ProfileSpec) ProfileSpec {
	p.Endpoint.BaseURL = cmp.Or(p.Endpoint.BaseURL, p.BaseURL)
	p.BaseURL = cmp.Or(p.BaseURL, p.Endpoint.BaseURL)
	p.Endpoint.Host = cmp.Or(p.Endpoint.Host, p.WorkspaceHost)
	p.WorkspaceHost = cmp.Or(p.WorkspaceHost, p.Endpoint.Host)
	p.AuthSpec.Kind = cmp.Or(p.AuthSpec.Kind, string(p.Auth))
	p.Auth = cmp.Or(p.Auth, reach.AuthKind(p.AuthSpec.Kind))
	p.AuthSpec.SecretRef = cmp.Or(p.AuthSpec.SecretRef, p.SecretName)
	p.SecretName = cmp.Or(p.SecretName, p.AuthSpec.SecretRef)
	p.AuthSpec.ClientIDRef = cmp.Or(p.AuthSpec.ClientIDRef, p.ClientIDSecret)
	p.ClientIDSecret = cmp.Or(p.ClientIDSecret, p.AuthSpec.ClientIDRef)
	p.AuthSpec.ClientSecretRef = cmp.Or(p.AuthSpec.ClientSecretRef, p.ClientSecretName)
	p.ClientSecretName = cmp.Or(p.ClientSecretName, p.AuthSpec.ClientSecretRef)
	if len(p.Agents) == 0 && len(p.AgentBindings) > 0 {
		p.Agents = slices.Sorted(maps.Keys(p.AgentBindings))
	}
	return p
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
			if profile.Surface != "" && !profile.Surface.Valid() {
				issues = append(issues, fmt.Sprintf("%s: unknown surface %q", profile.Login(), profile.Surface))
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
	rows := []ProviderSpec{
		builtinAIGateway(),
		{
			ID: route.ProviderAnthropic, Name: "Anthropic", Wire: route.WireAnthropic, Surface: route.SurfaceDirect,
			BaseURL: "https://api.anthropic.com", Auth: reach.AuthKey,
			AuthSpec: route.AuthSpec{Kind: string(reach.AuthKey), Header: "x-api-key", SecretRef: "ANTHROPIC_API_KEY"},
			Billing:  meter.BillingAPI,
			Endpoint: route.EndpointSpec{BaseURL: "https://api.anthropic.com", HTTPVersion: "1.1"},
		},
		builtinDatabricks(),
		builtinGitHub(),
		{
			ID: route.ProviderGoogle, Name: "Google", Wire: route.WireGemini, Surface: route.SurfaceDirect,
			BaseURL: "https://generativelanguage.googleapis.com/v1beta", Auth: reach.AuthKey,
			AuthSpec: route.AuthSpec{Kind: string(reach.AuthKey), Header: "x-goog-api-key", SecretRef: "GEMINI_API_KEY"},
			Billing:  meter.BillingAPI,
		},
		{
			ID: route.ProviderMagnitude, Name: "Magnitude", Wire: route.WireOpenAI, Surface: route.SurfaceServing,
			Auth: reach.AuthNone, Billing: meter.BillingFree, LastResort: true,
			Endpoint: route.EndpointSpec{
				Host: "127.0.0.1:10100", BaseURL: "http://127.0.0.1:10100/inference",
				WirePaths: map[route.Wire]string{route.WireOpenAI: "/v1", route.WireAnthropic: "/anthropic"},
			},
		},
		{
			ID: route.ProviderOpenAI, Name: "OpenAI", Wire: route.WireResponses, Surface: route.SurfaceDirect,
			BaseURL: "https://api.openai.com/v1", Auth: reach.AuthKey,
			AuthSpec:    route.AuthSpec{Kind: string(reach.AuthKey), Header: "Authorization", Prefix: "Bearer", SecretRef: "OPENAI_API_KEY"},
			ModelNaming: route.ModelNamingSpec{ServedTemplate: "{model}", VersionSeparator: "."},
			Billing:     meter.BillingAPI,
		},
	}
	for i := range rows {
		rows[i] = normalize(rows[i])
	}
	return rows
}

func builtinAIGateway() ProviderSpec {
	return ProviderSpec{
		ID: route.ProviderAIGateway, Name: "Databricks AI Gateway", Wire: route.WireAnthropic, Surface: route.SurfaceGateway,
		Pools: []route.Pool{route.PoolAIGateway}, Auth: reach.AuthOAuth, Billing: meter.BillingAPI, LastResort: true,
		AuthSpec: route.AuthSpec{Kind: string(reach.AuthOAuth), Header: "Authorization", Prefix: "Bearer"},
		Endpoint: route.EndpointSpec{
			BaseURL: "https://{host}/ai-gateway",
			WirePaths: map[route.Wire]string{
				route.WireAnthropic: "/anthropic",
				route.WireOpenAI:    "/mlflow/v1",
				route.WireResponses: "/mlflow/v1",
				route.WireGemini:    "/gemini/v1beta",
			},
			HeadersDrop: []string{
				"anthropic-beta:advanced-tool-use-2025-11-20",
				"anthropic-beta:advisor-tool-2026-03-01",
				"anthropic-beta:context-1m-*",
				"anthropic-beta:extended-cache-ttl-2025-04-11",
				"anthropic-beta:fast-mode-*",
				"anthropic-beta:message-threads-*",
				"anthropic-beta:redact-thinking-*",
			},
		},
		ModelNaming: route.ModelNamingSpec{ServedTemplate: "system.ai.{model}", VersionSeparator: "-"},
		ModelAliases: map[route.ModelID]route.ModelID{
			"claude-fable-5-1": "claude-fable-5-1-pre-efs-zdr",
			"claude-fable-5-2": "claude-fable-5-2-pre-efs-zdr",
		},
	}
}

func builtinDatabricks() ProviderSpec {
	return ProviderSpec{
		ID: route.ProviderDatabricks, Name: "Databricks", Wire: route.WireAnthropic, Surface: route.SurfaceServing,
		Pools:           []route.Pool{route.PoolAuto, route.PoolDatabricks, route.PoolAIGateway, route.PoolClaude, route.PoolHybrid},
		Auth:            reach.AuthOAuth,
		Billing:         meter.BillingAPI,
		AuthSpec:        route.AuthSpec{Kind: string(reach.AuthOAuth), Header: "Authorization", Prefix: "Bearer"},
		GatewayEndpoint: builtinAIGateway().Endpoint.Clone(),
		Endpoint: route.EndpointSpec{
			BaseURL:   "https://{host}/serving-endpoints",
			WirePaths: map[route.Wire]string{route.WireAnthropic: "/anthropic", route.WireGemini: "/gemini/v1beta"},
			HeadersDrop: []string{
				"anthropic-beta:advanced-tool-use-2025-11-20",
				"anthropic-beta:advisor-tool-2026-03-01",
				"anthropic-beta:context-1m-*",
				"anthropic-beta:extended-cache-ttl-2025-04-11",
				"anthropic-beta:fast-mode-*",
				"anthropic-beta:message-threads-*",
				"anthropic-beta:redact-thinking-*",
			},
		},
		ModelNaming: route.ModelNamingSpec{ServedTemplate: "databricks-{model}", VersionSeparator: "-"},
		ModelAliases: map[route.ModelID]route.ModelID{
			"claude-fable-5-1": "claude-fable-5-1-pre-efs-zdr",
			"claude-fable-5-2": "claude-fable-5-2-pre-efs-zdr",
		},
	}
}

func builtinGitHub() ProviderSpec {
	return ProviderSpec{
		ID: route.ProviderGitHub, Name: "GitHub Copilot", Wire: route.WireOpenAI, Surface: route.SurfaceCLI,
		Auth: reach.AuthCLI, Billing: meter.BillingSubscription,
		AuthSpec: route.AuthSpec{
			Kind: string(reach.AuthCLI), Header: "Authorization", Prefix: "Bearer",
			SecretRef: "COPILOT_GITHUB_TOKEN", AccountCommand: []string{"gh", "auth", "token", "--user", "{account}"},
		},
		Endpoint: route.EndpointSpec{
			BaseURL: "https://api.githubcopilot.com",
			HeadersAdd: map[string]string{
				"Copilot-Integration-Id": "copilot-developer-cli", "Editor-Version": "vscode/1.99.0",
			},
		},
		ModelNaming: route.ModelNamingSpec{
			ServedTemplate: "{model}", VersionSeparator: ".",
			ModelWires: map[string]route.Wire{"gpt-": route.WireResponses, "grok-": route.WireResponses},
		},
	}
}
