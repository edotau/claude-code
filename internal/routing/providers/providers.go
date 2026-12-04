// Package providers is the model-routing registry: named upstreams, their gateway routes per wire
// dialect, credential sources, and the alias→model pins a launch or routed request resolves against.
package providers

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/url"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/served"
)

// Wire protocols a provider route can speak; the strings live in internal/served.
const (
	ProtocolAnthropic = served.ProtocolAnthropic
	ProtocolOpenAI    = served.ProtocolOpenAI
	ProtocolResponses = served.ProtocolResponses
	ProtocolGemini    = served.ProtocolGemini
)

const GroupDatabricks = "databricks"

// providerLocal files a row the writers could not place under a known provider.
const providerLocal = "local"

// HeaderLines renders headers as sorted "Name: value" lines joined by newlines (the env and settings wire form).
func HeaderLines(h map[string]string) string {
	lines := make([]string, 0, len(h))
	for _, k := range slices.Sorted(maps.Keys(h)) {
		lines = append(lines, k+": "+h[k])
	}
	return strings.Join(lines, "\n")
}

// Provider is one upstream: a direct API or a gateway exposing several dialects under one host.
type Provider struct {
	Name string `json:"-"`
	// Provider is the parent key of the registry row (anthropic, databricks, github, openai, google).
	Provider string `json:"provider,omitempty"`
	// Login is the account login on the provider (a GitHub user for a github profile); not a secret.
	Login string `json:"login,omitempty"`
	// Protocol is the wire protocol BaseURL itself speaks; Routes add further dialects (gateway paths).
	Protocol     string            `json:"protocol"`
	BaseURL      string            `json:"base_url"`
	Routes       map[string]string `json:"routes,omitempty"`
	Auth         Auth              `json:"auth"`
	TokenCommand []string          `json:"tokenCommand,omitzero"`
	Models       map[string]string `json:"models,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
	// OpencodeFallback is the model id opencode substitutes when an alias resolves to "auto", absent from its catalog.
	OpencodeFallback string `json:"opencode_fallback,omitempty"`
	// OpencodeID is this provider's key in opencode's auth.json and catalog; empty means opencode cannot route to it.
	OpencodeID string `json:"opencodeID,omitempty"`
	// Preset names an expansion ("databricks") that derives protocol/base_url/routes/auth/models/env at load.
	Preset string `json:"preset,omitempty"`
	// Host is the one workspace URL a preset derives from (https, no path).
	Host string `json:"host,omitempty"`
	// CLIProfile is the ~/.databrickscfg profile a databricks preset's auth commands use.
	CLIProfile string            `json:"cliProfile,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	// ModelPrefix is the wire-id prefix a databricks preset derives; WireModel does not read it; SpellingRule still does.
	ModelPrefix string `json:"modelPrefix,omitempty"`
	// Options are a preset row's non-secret knobs (databricks: options.wire serving).
	Options Options `json:"options,omitzero"`
	// Concurrency is how many agents this profile runs at once machine-wide; 0 = inflight.Base.
	Concurrency int `json:"concurrency,omitempty"`
}

const oneMMarker = "[1m]"

// UnmarshalJSON decodes a row and resolves a key row's default header from its protocol.
func (p *Provider) UnmarshalJSON(b []byte) error {
	type plain Provider // no UnmarshalJSON, so the alias cannot recurse
	if err := json.Unmarshal(b, (*plain)(p)); err != nil {
		return err
	}
	p.Auth.resolveKeyHeader(p.Protocol)
	return nil
}

// MarshalJSON redacts an inline Headers token and sets has_secret_headers; a raw-map writer must not use Marshal.
func (p Provider) MarshalJSON() ([]byte, error) {
	type plain Provider // no MarshalJSON, so the alias cannot recurse
	v := plain(p)
	v.Headers = textutil.RedactSecretMap(p.Headers)
	return json.Marshal(struct {
		plain
		HasSecretHeaders bool `json:"has_secret_headers,omitempty"`
	}{v, textutil.AnySecret(p.Headers)})
}

// Auth names where the credential comes from; the first non-empty source wins (see Credential).
type Auth struct {
	Type    string `json:"type,omitempty"` // oauth | m2m | pat | key | cli | none
	Header  string `json:"header,omitempty"`
	Env     string `json:"env,omitempty"`
	File    string `json:"file,omitempty"`
	Command string `json:"command,omitempty"`
	// seconds a Command result may be cached; 0 = 300
	TTL   int    `json:"ttl,omitempty"`
	Login string `json:"login,omitempty"`
	// RefreshCommand forces a fresh credential; run when Command's token is near expiry or on a 401.
	RefreshCommand string `json:"refreshCommand,omitempty"`
	ClientID       string `json:"clientId,omitempty"`
	SPClientID     string `json:"spClientId,omitempty"`
	// AccountID and WorkspaceID are non-secret Databricks ids, shown in --list json and in the databricks config plan.
	AccountID   string `json:"accountId,omitempty"`
	WorkspaceID string `json:"workspaceId,omitempty"`
}

// APIKeyAuth reports whether p bills per token on a harness-held key, not a subscription login (ledger gate).
func (p Provider) APIKeyAuth() bool {
	return p.Auth.HeaderStyle() != ""
}

// Route returns the base URL serving dialect: an explicit route (absolute or joined to BaseURL), else BaseURL.
func (p Provider) Route(dialect string) (string, bool) {
	if r, ok := p.Routes[dialect]; ok && r != "" {
		if u, err := url.Parse(r); err == nil && u.IsAbs() {
			return strings.TrimRight(r, "/"), true
		}
		return strings.TrimRight(p.BaseURL, "/") + "/" + strings.Trim(r, "/"), true
	}
	if dialect == p.Protocol && p.BaseURL != "" {
		return strings.TrimRight(p.BaseURL, "/"), true
	}
	return "", false
}

func (p Provider) Dialects() []string {
	seen := map[string]bool{}
	if p.Protocol != "" && p.BaseURL != "" {
		seen[p.Protocol] = true
	}
	for d, r := range p.Routes {
		if r != "" {
			seen[d] = true
		}
	}
	out := make([]string, 0, len(seen))
	for d := range seen {
		out = append(out, d)
	}
	slices.Sort(out)
	return out
}

// AliasOf reverse-maps a model id to the alias it occupies in this provider, for cross-provider failover.
func (p Provider) AliasOf(model string) string {
	for _, alias := range models.AliasNames {
		if id, ok := p.Models[alias]; ok && sameModel(id, model) {
			return alias
		}
	}
	return ""
}

// sameModel reports whether two model ids name the same model, whatever their [1m] marker or wire prefix.
func sameModel(a, b string) bool { return a == b || models.SameModel(a, b) }

// Registry is the merged provider table plus the default selection and failover ladder.
type Registry struct {
	Default   string               `json:"default"`
	Fallback  []string             `json:"fallback,omitempty"`
	Providers map[string]*Provider `json:"providers"`
	// OpencodePlugins renders opencode's own `plugin` config key; empty (the default) leaves it untouched.
	OpencodePlugins []string `json:"opencodePlugins,omitempty"`
	// AgentPlans names each agent's sign-in plans for configure's mode column, keyed by agent name.
	AgentPlans map[string][]Plan `json:"agentPlans,omitempty"`
	// AgentPlanFormat renders a plan's mode column from {provider} {mode} {tier} {id}; empty = lowercase default.
	AgentPlanFormat string `json:"agentPlanFormat,omitempty"`
	// Routing is the one routing object (routing.go): weights, cells, switches, ladders, opencode's sub-pick knobs.
	Routing Routing `json:"routing,omitzero"`
	// profile names in declared order (defaults first, then new overlay rows); see ProfilesOf
	order []string
}

// RouteCell is one overlay cell for internal/router's table.
type RouteCell struct {
	Model   string `json:"model,omitempty"`
	Effort  string `json:"effort,omitempty"`
	Account string `json:"account_key,omitempty"`
}

// RouteAgents are the routing table's columns, in roster order; internal/router embeds the same list.
var RouteAgents = []string{agentid.Claude, agentid.Copilot, agentid.Codex, agentid.OpenCode, agentid.Gemini, agentid.Pi}

// RouteAliases are the routed aliases, strongest first; fable stays Claude Code's own alias.
var RouteAliases = []string{models.Opus, models.Sonnet, models.Haiku}

// routeWeightNames are the dimensions a route weights map must sum to 1 over; router owns scoring, this package shape.
var routeWeightNames = []string{"price", "headroom", "latency"}

// OwnLoginAccountKeys are each vendor's own CLI login on its own subscription (the hops a databricks route keeps).
var OwnLoginAccountKeys = []string{"anthropic·ultra", "openai·chatgpt", "google·antigravity", "opencode·go"}

// routeBillingKeys are the routing table's static account_key values; a "github·" prefix also passes (added at load).
var routeBillingKeys = append(slices.Clone(OwnLoginAccountKeys), "github·copilot",
	"opencode·github-copilot", "opencode·openai", "opencode·nvidia", "opencode·zen-free")

// routeOpencodeModelPrefixes are the prefixes an opencode override cell may carry.
var routeOpencodeModelPrefixes = []string{"opencode-go", "opencode", "github-copilot", "openai", "nvidia"}

// OpencodeOwnModel reports a `<sub>/<model>` id opencode runs on its own login, not on a workspace.
func OpencodeOwnModel(model string) bool {
	return slices.Contains(routeOpencodeModelPrefixes, routeModelPrefix(model))
}

// RouteOpencodeSubIDs are the ids routing.opencode.ladder may name; kept in sync with router's opencode_sub keys.
var RouteOpencodeSubIDs = []string{"opencode-go", "github-copilot", "openai", "nvidia"}

// validRouteAccountKey reports whether key is a known static billing key or the "github·" dynamic family.
func validRouteAccountKey(key string) bool {
	return strings.HasPrefix(key, "github·") || slices.Contains(routeBillingKeys, key)
}

// routeModelPrefix returns the provider prefix of a "prefix/model" id ("" when model carries no prefix).
func routeModelPrefix(model string) string {
	prefix, _, ok := strings.Cut(model, "/")
	if !ok {
		return ""
	}
	return prefix
}

// ValidateRouteWeights requires one weight per routeWeightNames entry in [0,1] summing to 1; an empty map is skipped.
func ValidateRouteWeights(weights map[string]float64) error {
	if len(weights) == 0 {
		return nil
	}
	sum := 0.0
	for name := range weights {
		if !slices.Contains(routeWeightNames, name) {
			return fmt.Errorf("route weight %q is not a known dimension", name)
		}
	}
	for _, name := range routeWeightNames {
		w, ok := weights[name]
		// a missing latency reads as 0 so an overlay saved before it still loads
		if !ok && name != "latency" || w < 0 || w > 1 {
			return fmt.Errorf("route weight %q missing or outside [0,1]", name)
		}
		sum += w
	}
	if math.Abs(sum-1) > 1e-9 {
		return fmt.Errorf("route weights sum to %g, want 1", sum)
	}
	return nil
}

// Plan is one sign-in plan: ID matches the plan ID the login reports (* globs); Tier and Provider override detection.
type Plan struct {
	ID       string `json:"id"`
	Tier     string `json:"tier,omitempty"`
	Provider string `json:"provider,omitempty"`
}

// Get returns the named profile, also by the provider·profile label `ask` prints, or an error naming the known ones.
func (r *Registry) Get(name string) (*Provider, error) {
	if p, ok := r.Providers[name]; ok {
		return p, nil
	}
	if provider, profile, ok := strings.Cut(name, "·"); ok {
		if p, ok := r.Providers[profile]; ok && p.Provider == provider {
			return p, nil
		}
	}
	return nil, fmt.Errorf("unknown profile %q (known: %s)", name, strings.Join(r.Names(), ", "))
}

func (r *Registry) Row(name string) *Provider {
	if r == nil || name == "" {
		return nil
	}
	return r.Providers[name]
}

// Account is a profile's route-state account key: the structured <provider>·<profile> pair.
func (p *Provider) Account() string {
	if p.Provider == "" {
		return p.Name
	}
	return p.Provider + "·" + p.Name
}

// httpsDefaultPortSuffix is the default https port suffix stripped when normalizing origins.
const httpsDefaultPortSuffix = ":443"

// EndpointHost returns p's normalized upstream origin (scheme://host without default port), or "" when none.
func (p *Provider) EndpointHost() string {
	if p == nil {
		return ""
	}
	if h := PresetHost(p.Host); h != "" {
		return strings.TrimSuffix(strings.ToLower(h), httpsDefaultPortSuffix)
	}
	raw := strings.TrimSpace(p.BaseURL)
	if raw == "" {
		for _, d := range []string{ProtocolAnthropic, ProtocolOpenAI, ProtocolResponses, ProtocolGemini} {
			if u, ok := p.Route(d); ok && strings.TrimSpace(u) != "" {
				raw = strings.TrimSpace(u)
				break
			}
		}
	}
	return originOf(raw)
}

func originOf(raw string) string {
	if !strings.Contains(raw, "://") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	scheme, host := strings.ToLower(u.Scheme), strings.ToLower(u.Host)
	switch scheme {
	case "https":
		host = strings.TrimSuffix(host, httpsDefaultPortSuffix)
	case "http":
		host = strings.TrimSuffix(host, ":80")
	}
	return scheme + "://" + host
}

func (p *Provider) DatabricksUsable() bool {
	if p == nil || p.Preset != PresetDatabricks {
		return false
	}
	_, err := Credential(context.Background(), p)
	return Verdict(err) == VerdictOK
}

// ProfilesOf lists a provider's profile names in declared order; a row built in Go without a position follows, sorted.
func (r *Registry) ProfilesOf(provider string) []string {
	var out []string
	for _, n := range r.order {
		if p := r.Providers[n]; p != nil && p.Provider == provider {
			out = append(out, n)
		}
	}
	var rest []string
	for n, p := range r.Providers {
		if p != nil && p.Provider == provider && !slices.Contains(r.order, n) {
			rest = append(rest, n)
		}
	}
	slices.Sort(rest)
	return append(out, rest...)
}

func (r *Registry) KeyPresent(provider string) (*Provider, bool) {
	p := r.ProfileBy(provider, AuthKey)
	return p, p != nil && CredentialPresent(p)
}

// firstProfile is the first profile under provider that match accepts, or nil.
func (r *Registry) firstProfile(provider string, match func(*Provider) bool) *Provider {
	for _, n := range r.ProfilesOf(provider) {
		if p := r.Providers[n]; match(p) {
			return p
		}
	}
	return nil
}

// ProfileBy is the first profile under provider signing in by method (key, cli, ...), or nil.
func (r *Registry) ProfileBy(provider, method string) *Provider {
	return r.firstProfile(provider, func(p *Provider) bool { return p.Auth.Method() == method })
}

// ProfileName is p's name, "" for nil.
func ProfileName(p *Provider) string {
	if p == nil {
		return ""
	}
	return p.Name
}

// IdentityNote is " · identity sp" for a profile paired with a service principal, else "".
func IdentityNote(profile string) string {
	reg, err := LoadShared()
	if err != nil {
		return ""
	}
	p, ok := reg.Providers[profile]
	if !ok || p == nil || p.Auth.SPClientID == "" {
		return ""
	}
	return " · identity sp"
}

// LoginProfile is the first profile under provider whose Auth.Login is login.
func (r *Registry) LoginProfile(provider, login string) (*Provider, bool) {
	p := r.firstProfile(provider, func(p *Provider) bool { return p.Auth.Login == login })
	return p, p != nil
}

// Names lists profile names, sorted.
func (r *Registry) Names() []string {
	return slices.Sorted(maps.Keys(r.Providers))
}

// validate reports registry errors: unknown dialects, missing base URLs, dangling default/fallback names.
func (r *Registry) validate() error {
	var errs []string
	valid := map[string]bool{ProtocolAnthropic: true, ProtocolOpenAI: true, ProtocolResponses: true, ProtocolGemini: true}
	names := r.Names()
	for _, n := range names {
		errs = append(errs, validateProvider(n, r.Providers[n], valid)...)
	}
	// the opencode hub picks the owner of an id, so each has one (chatgpt, not openai, owns "openai")
	errs = append(errs, uniqueOwner(r, names, func(p *Provider) string { return p.OpencodeID },
		"%s and %s both claim opencodeID %q; one profile owns it")...)
	secret := func(p *Provider) string { return cmp.Or(AuthSecretName(p), keySecretName(p)) }
	errs = append(errs, uniqueOwner(r, names, secret, "%s and %s would share sealed secret %s; rename one")...)
	errs = append(errs, validateOneLastResort(r)...)
	errs = append(errs, validateNameRefs(r)...)
	errs = append(errs, validateRouting(r.Routing)...)
	errs = append(errs, validateLadders(r)...)
	if len(errs) > 0 {
		return fmt.Errorf("providers: %s", strings.Join(errs, "; "))
	}
	return nil
}

// uniqueOwner reports every pair of providers whose key (blank = none) collides; msg takes (owner, name, key).
func uniqueOwner(r *Registry, names []string, key func(*Provider) string, msg string) []string {
	var errs []string
	owner := map[string]string{}
	for _, n := range names {
		k := key(r.Providers[n])
		if k == "" {
			continue
		}
		if o, ok := owner[k]; ok {
			errs = append(errs, fmt.Sprintf(msg, o, n, k))
			continue
		}
		owner[k] = n
	}
	return errs
}

// validateProvider checks one provider's dialect, routes, and auth shape.
func validateProvider(n string, p *Provider, valid map[string]bool) []string {
	var errs []string
	if len(p.TokenCommand) > 0 && strings.TrimSpace(p.TokenCommand[0]) == "" {
		errs = append(errs, n+": tokenCommand needs an executable")
	}
	if !valid[p.Protocol] {
		errs = append(errs, fmt.Sprintf("%s: protocol %q is not supported", n, p.Protocol))
	}
	if p.BaseURL == "" && len(p.Routes) == 0 {
		errs = append(errs, n+": needs base_url or routes")
	}
	for d := range p.Routes {
		if !valid[d] {
			errs = append(errs, fmt.Sprintf("%s: route dialect %q unknown", n, d))
		}
	}
	errs = append(errs, validateAuthKind(n, p)...)
	errs = append(errs, validateAuthType(n, p)...)
	errs = append(errs, validatePreset(n, p)...)
	errs = append(errs, validateLastResort(n, p)...)
	errs = append(errs, validateEnv(n, p.Env)...)
	if p.OpencodeFallback == "auto" {
		errs = append(errs, n+": opencode_fallback cannot itself be \"auto\"")
	}
	return errs
}

// validateAuthKind checks auth.type is known and auth.login sits only on a cli row.
func validateAuthKind(n string, p *Provider) []string {
	var errs []string
	if _, ok := authTable[p.Auth.Type]; !ok {
		errs = append(errs, fmt.Sprintf("%s: auth.type %q unknown", n, p.Auth.Type))
	}
	if p.Auth.Login != "" && p.Auth.Type != AuthCLI {
		errs = append(errs, n+": auth.login needs auth.type cli")
	}
	return errs
}

// validateNameRefs checks default/fallback names against known providers; validateRouting checks opencode ladder names.
func validateNameRefs(r *Registry) []string {
	var errs []string
	for _, n := range append([]string{r.Default}, r.Fallback...) {
		if _, ok := r.Providers[n]; n != "" && !ok {
			errs = append(errs, fmt.Sprintf("default/fallback names unknown provider %q", n))
		}
	}
	return errs
}
