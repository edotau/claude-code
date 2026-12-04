package serving

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/served"
)

// Scope separates accounts and routes without persisting tokens or token fingerprints.
type Scope struct {
	Profile      string `json:"profile"`
	CLIProfile   string `json:"cli_profile"`
	Host         string `json:"host"`
	Spelling     string `json:"spelling"`
	SubjectID    string `json:"subject_id"`
	AnthropicURL string `json:"anthropic_url"`
	OpenAIURL    string `json:"openai_url"`
	ResponsesURL string `json:"responses_url"`
	GeminiURL    string `json:"gemini_url,omitempty"`
}

// Snapshot is a cached discovery snapshot; CacheHit describes this read and is never persisted.
type Snapshot struct {
	Schema       int                   `json:"schema"`
	Scope        Scope                 `json:"scope"`
	DiscoveredAt time.Time             `json:"discovered_at"`
	Models       []providers.ModelInfo `json:"models"`
	CheckedAt    time.Time             `json:"checked_at,omitzero"`
	Checks       []CheckResult         `json:"checks,omitempty"`
	CacheHit     bool                  `json:"-"`
	Identity     string                `json:"-"` // credential identity Discover ran as; Save keys the remembered subject by it
}

func NewScope(p *providers.Provider, subject string) (Scope, error) {
	if p == nil || p.Preset != providers.PresetDatabricks || p.SpellingRule() != "databricks-serving" ||
		(p.Options.Wire != "" && p.Options.Wire != providers.WireServing) {
		return Scope{}, errors.New("requires a Databricks serving profile")
	}
	host := providers.PresetHost(p.Host)
	if host == "" {
		return Scope{}, errors.New("serving discovery requires an HTTPS workspace host")
	}
	host = strings.TrimSuffix(strings.ToLower(host), ":443")
	routes, err := servingClientRoutes(p, host)
	if err != nil {
		return Scope{}, err
	}
	geminiURL := routes[providers.ProtocolGemini]
	if geminiURL == served.BaseURL(host, providers.ProtocolGemini) {
		geminiURL = "" // preset-derived default: omitting it preserves existing discovery cache hashes
	}
	return Scope{Profile: p.Name, CLIProfile: p.CLIProfile, Host: host,
		Spelling: p.SpellingRule(), SubjectID: subject, AnthropicURL: routes[providers.ProtocolAnthropic],
		OpenAIURL: routes[providers.ProtocolOpenAI], ResponsesURL: routes[providers.ProtocolResponses],
		GeminiURL: geminiURL}, nil
}

// servingClientRoutes preserves resolved bases but rejects routes outside the workspace's serving subtree.
func servingClientRoutes(p *providers.Provider, host string) (map[string]string, error) {
	routes := make(map[string]string)
	for _, dialect := range []string{providers.ProtocolAnthropic, providers.ProtocolOpenAI, providers.ProtocolResponses, providers.ProtocolGemini} {
		base, ok := p.Route(dialect)
		if !ok {
			continue
		}
		u, err := url.Parse(base)
		if err != nil || !servingRouteOK(u, host) {
			return nil, errors.New("resolved client routes must stay under this workspace's HTTPS serving-endpoints path")
		}
		routes[dialect] = base
	}
	return routes, nil
}

// servingRouteOK reports whether u is a plain https URL on host under the serving-endpoints path.
func servingRouteOK(u *url.URL, host string) bool {
	plain := u.Scheme == "https" && u.User == nil && u.RawQuery == "" && !u.ForceQuery &&
		u.Fragment == "" && u.RawPath == "" && u.Opaque == ""
	return plain && "https://"+strings.TrimSuffix(strings.ToLower(u.Host), ":443") == host && servingPathOK(u.Path)
}

func servingPathOK(p string) bool {
	if path.Clean(p) != p || strings.ContainsAny(p, "\\%") {
		return false
	}
	return p == "/serving-endpoints" || strings.HasPrefix(p, "/serving-endpoints/")
}

// ValidateIdentity validates current authentication, not model permissions; redirects are refused.
func ValidateIdentity(ctx context.Context, p *providers.Provider) (string, error) {
	scope, err := NewScope(p, "")
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	status, body, authErr, err := identityResponse(ctx, p, scope.Host)
	switch {
	case authErr != nil:
		return "", errors.New("identity authentication failed; check profile credentials")
	case status == 0:
		return "", errors.New("identity validation request failed; check authentication and connectivity")
	case status != http.StatusOK:
		return "", fmt.Errorf("identity validation failed (HTTP %d); no cached discovery used", status)
	case err != nil:
		return "", errors.New("cannot read bounded identity response")
	}
	return parseIdentity(body)
}

func identityResponse(ctx context.Context, p *providers.Provider, host string) (int, []byte, error, error) {
	var authErr error
	status, body, _, err := httpx.Do(ctx, httpx.Call{Client: http.DefaultClient, NoRedirect: true, Limit: 64 << 10,
		URL:      host + "/api/2.0/preview/scim/v2/Me?attributes=id,active",
		Attempts: 3, Base: 500 * time.Millisecond, Retry: textutil.RetriableGET,
		Authorize: func(h http.Header) error { authErr = providers.Authorize(ctx, p, h); return authErr }})
	return status, body, authErr, err
}

func parseIdentity(body []byte) (string, error) {
	var identity struct {
		ID     string `json:"id"`
		Active *bool  `json:"active"`
	}
	if json.Unmarshal(body, &identity) != nil || strings.TrimSpace(identity.ID) == "" ||
		(identity.Active != nil && !*identity.Active) {
		return "", errors.New("identity response is invalid or inactive; no cached discovery used")
	}
	return identity.ID, nil
}

// DiscoveryKeyPrefix starts every model-discovery cache record name (vault.CachePrefixes lists it).
const DiscoveryKeyPrefix = "model-discovery/v1/"

func servingDiscoveryKey(scope Scope) string {
	data, _ := json.Marshal(scope) // only string fields
	return DiscoveryKeyPrefix + textutil.SHA256Hex(data)
}

// SubjectKeyPrefix starts every remembered-subject cache record name.
const SubjectKeyPrefix = "model-discovery-subject/v1/"

// identityTag labels the credential selected for p's discovery cache.
func identityTag(ctx context.Context, p *providers.Provider) string {
	return providers.CredentialKind(ctx, p)
}

// subjectKey names p's remembered subject: a hash of its scope minus the subject plus its non-secret auth identity.
func subjectKey(p *providers.Provider, identity string) (string, error) {
	scope, err := NewScope(p, "")
	if err != nil {
		return "", err
	}
	a := p.Auth
	// only strings: a changed host, auth type or client id changes the key
	data, _ := json.Marshal([]any{scope, a.Type, a.Header, a.Env, a.File, a.Command, a.Login, a.ClientID, a.SPClientID, identity})
	return SubjectKeyPrefix + textutil.SHA256Hex(data), nil
}

// RecallSubjectCtx is the subject last validated for p as ctx's identity, read from the vault with no network.
func RecallSubjectCtx(ctx context.Context, p *providers.Provider) (subject string, found bool, err error) {
	name, err := subjectKey(p, identityTag(ctx, p))
	if err != nil {
		return "", false, err
	}
	raw, found, err := vault.ReadCache(name)
	if err != nil {
		return "", false, errors.New("cannot read or decrypt remembered subject")
	}
	subject = strings.TrimSpace(raw)
	return subject, found && subject != "", nil
}

func Read(scope Scope, refresh bool) (Snapshot, bool, error) {
	raw, found, err := vault.ReadCache(servingDiscoveryKey(scope))
	if err != nil {
		return Snapshot{}, false, errors.New("cannot read or decrypt discovery cache; refresh cannot bypass vault access")
	}
	var snapshot Snapshot
	if found && !validCachedSnapshot(raw, scope, &snapshot) {
		if refresh {
			return Snapshot{}, false, nil // only successfully decrypted, invalid payloads may be replaced
		}
		return Snapshot{}, false, errors.New("invalid discovery cache payload; use --refresh to rediscover")
	}
	snapshot.Checks = SanitizeChecks(snapshot.Checks)
	return snapshot, found, nil
}

// validCachedSnapshot decodes raw into snapshot and reports whether it is a complete schema-1 snapshot for scope.
func validCachedSnapshot(raw string, scope Scope, snapshot *Snapshot) bool {
	if json.Unmarshal([]byte(raw), snapshot) != nil || snapshot.Scope != scope || !completeSnapshot(*snapshot) {
		return false
	}
	dropLegacyGateway(raw, snapshot)
	return true
}

// dropLegacyGateway removes the system.ai endpoints an older binary stored in Models with a "Gateway":true marker.
func dropLegacyGateway(raw string, snapshot *Snapshot) {
	var legacy struct {
		Models []struct {
			ID      string
			Gateway bool
		}
	}
	if json.Unmarshal([]byte(raw), &legacy) != nil {
		return
	}
	hide := map[string]bool{}
	for _, m := range legacy.Models {
		if m.Gateway {
			hide[m.ID] = true
		}
	}
	if len(hide) > 0 {
		snapshot.Models = slices.DeleteFunc(snapshot.Models, func(m providers.ModelInfo) bool { return hide[m.ID] })
	}
}

// Discover reads under a subject validated within identityTTL, else validates first; refresh skips stale discovery.
func Discover(ctx context.Context, p *providers.Provider, refresh bool) (Snapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	subject, err := currentSubject(ctx, p, refresh)
	if err != nil {
		return Snapshot{}, err
	}
	scope, err := NewScope(p, subject)
	if err != nil {
		return Snapshot{}, err
	}
	old, found, err := Read(scope, refresh)
	if err != nil {
		return Snapshot{}, err
	}
	identity := identityTag(ctx, p)
	if found && !refresh {
		old.CacheHit, old.Identity = true, identity
		return old, nil
	}
	infos, err := providers.ListModels(ctx, p)
	if err != nil {
		return Snapshot{}, errors.New("serving endpoints discovery failed; no stale cache fallback")
	}
	return Snapshot{Schema: 1, Scope: scope, DiscoveredAt: time.Now().UTC(), Models: infos,
		CheckedAt: old.CheckedAt, Checks: old.Checks, Identity: identity}, nil
}

const identityTTL = 15 * time.Minute

// validated is the cached sidecar: the SCIM subject validated for the credential whose JWT sub is TokenSub.
type validated struct {
	Subject  string    `json:"subject"`
	TokenSub string    `json:"token_sub"`
	At       time.Time `json:"at"`
}

// currentSubject is the remembered subject when the live credential's JWT sub matches a fresh sidecar, else /Me's.
func currentSubject(ctx context.Context, p *providers.Provider, refresh bool) (string, error) {
	sub := credentialSub(ctx, p)
	name, kerr := validatedKey(p, identityTag(ctx, p))
	if !refresh && sub != "" && kerr == nil {
		if v, ok := readValidated(name); ok && v.TokenSub == sub {
			return v.Subject, nil
		}
	}
	subject, err := ValidateIdentity(ctx, p)
	if err != nil || sub == "" || kerr != nil || credentialSub(ctx, p) != sub { // remember only a stable identity
		return subject, err
	}
	rememberValidated(p, name, validated{Subject: subject, TokenSub: sub, At: time.Now().UTC()})
	return subject, nil
}

// rememberValidated stores the sidecar like Save stores a snapshot; a lost write costs one /Me call later.
func rememberValidated(p *providers.Provider, name string, v validated) {
	b, _ := json.Marshal(v) // only strings and a time
	_ = vault.Update(func(tx *vault.Tx) error {
		return tx.PutCache(name, string(b), "databricks/"+p.Name, v.At)
	})
}

// credentialSub is the JWT sub claim of p's credential, "" for an opaque token or a credential error.
func credentialSub(ctx context.Context, p *providers.Provider) string {
	v, err := providers.Credential(ctx, p)
	var claims struct {
		Sub string `json:"sub"`
	}
	if err != nil || !textutil.JWTClaims(v, &claims) {
		return ""
	}
	return strings.TrimSpace(claims.Sub)
}

// validatedKey names p's sidecar beside its remembered subject, under the same scope and auth identity.
func validatedKey(p *providers.Provider, identity string) (string, error) {
	name, err := subjectKey(p, identity)
	if err != nil {
		return "", err
	}
	return SubjectKeyPrefix + textutil.SHA256Hex([]byte("validated\x00"+name)), nil
}

// readValidated returns the sidecar under name when it is complete and younger than identityTTL.
func readValidated(name string) (validated, bool) {
	var v validated
	raw, found, err := vault.ReadCache(name)
	if err != nil || !found || json.Unmarshal([]byte(raw), &v) != nil || v.Subject == "" || v.TokenSub == "" {
		return validated{}, false
	}
	age := time.Since(v.At)
	return v, age >= 0 && age < identityTTL
}

// SanitizeChecks retains only probe measurements, never error bodies or credential diagnostics.
func SanitizeChecks(checks []CheckResult) []CheckResult {
	var out []CheckResult
	for _, c := range checks {
		if c.Status != StatusOK && c.Status != StatusFail && c.Status != StatusMissing && c.Status != StatusTransient &&
			c.Status != StatusBroken {
			continue
		}
		tools := ""
		if c.Tools == "yes" || c.Tools == "no" {
			tools = c.Tools
		}
		out = append(out, CheckResult{ID: c.ID, Status: c.Status, HTTP: c.HTTP, LatencyMS: c.LatencyMS, Tools: tools,
			CheckedAt: c.CheckedAt})
	}
	return out
}

// completeSnapshot reports whether snapshot is schema 1 with a discovery time, and a check time when it has checks.
func completeSnapshot(snapshot Snapshot) bool {
	return snapshot.Schema == 1 && !snapshot.DiscoveredAt.IsZero() &&
		(len(snapshot.Checks) == 0 || !snapshot.CheckedAt.IsZero())
}

// Save stores the non-secret snapshot in vault.Cache (no master key); the menu overlay is unchanged.
func Save(p *providers.Provider, snapshot Snapshot) error {
	scope, err := NewScope(p, snapshot.Scope.SubjectID)
	if err != nil {
		return err
	}
	if scope != snapshot.Scope || strings.TrimSpace(scope.SubjectID) == "" || !completeSnapshot(snapshot) {
		return errors.New("invalid discovery snapshot scope or schema")
	}
	snapshot.Checks = SanitizeChecks(snapshot.Checks)
	data, err := json.Marshal(snapshot)
	if err != nil {
		return errors.New("cannot encode discovery snapshot")
	}
	name := servingDiscoveryKey(scope)
	identity := snapshot.Identity
	if identity == "" {
		identity = identityTag(context.Background(), p)
	}
	subjectName, err := subjectKey(p, identity)
	if err != nil {
		return err
	}
	label := "databricks/" + scope.Profile
	if err := vault.Update(func(tx *vault.Tx) error {
		if err := tx.PutCache(subjectName, scope.SubjectID, label, time.Now().UTC()); err != nil {
			return err
		}
		return tx.PutCache(name, string(data), label, snapshot.DiscoveredAt)
	}); err != nil {
		return errors.New("cannot write discovery cache; check vault access")
	}
	return nil
}

// snapshotTTL is the default life of a cached snapshot; cacheTTLEnv overrides it.
const (
	snapshotTTL = 24 * time.Hour
	cacheTTLEnv = "HARNESS_MODEL_CACHE_TTL"
)

// CacheTTL is the snapshot life; an unset or invalid HARNESS_MODEL_CACHE_TTL gives the default (invalid warns).
func CacheTTL() time.Duration {
	raw := strings.TrimSpace(os.Getenv(cacheTTLEnv))
	if raw == "" {
		raw = strings.TrimSpace(providers.CustomEnv()[cacheTTLEnv])
	}
	if raw == "" {
		return snapshotTTL
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		fmt.Fprintf(os.Stderr, "serving: %s=%q is not a positive Go duration; using %s\n", cacheTTLEnv, raw, snapshotTTL)
		return snapshotTTL
	}
	return d
}

// RecallCtx reads p's snapshot under the subject remembered for ctx's identity; ok is false on any miss or error.
func RecallCtx(ctx context.Context, p *providers.Provider) (Snapshot, bool) {
	subject, found, err := RecallSubjectCtx(ctx, p)
	if err != nil || !found {
		return Snapshot{}, false
	}
	scope, err := NewScope(p, subject)
	if err != nil {
		return Snapshot{}, false
	}
	snap, found, err := Read(scope, true)
	if err != nil || !found {
		return Snapshot{}, false
	}
	return snap, true
}

// WarmServed saves infos as profile's listing unless the file is newer or infos is empty.
func WarmServed(profile string, infos []providers.ModelInfo, at time.Time) error {
	return saveServed("", profile, "", infos, at)
}

// WarmServedFor saves infos scoped to p's provider, profile and host unless a newer listing for the same host exists.
func WarmServedFor(p *providers.Provider, infos []providers.ModelInfo, at time.Time) error {
	if p == nil {
		return nil
	}
	prov := p.Provider
	if prov == "" {
		prov = p.Preset
	}
	return saveServed(prov, p.Name, p.EndpointHost(), infos, at)
}

func saveServed(provider, profile, host string, infos []providers.ModelInfo, at time.Time) error {
	if len(infos) == 0 {
		return nil
	}
	s := served.Served{Provider: provider, Profile: profile, Host: host, FetchedAt: at.UTC()}
	for _, m := range infos {
		s.Models = append(s.Models, served.ServedModel{ID: m.ID, Task: m.Task, Ready: m.Ready, APITypes: m.APITypes,
			ModelClass: m.ModelClass, Context: m.ContextToken, Output: m.OutputToken})
	}
	// a file dated past clockSkew ahead of at or from another host is replaced, or it would block later warms
	return served.Save(s, func(cur served.Served) bool {
		return cur.FetchedAt.After(at) && cur.Fresh(at) && strings.EqualFold(cur.Host, host)
	})
}
