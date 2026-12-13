// Package auth acquires upstream credentials, caches minted tokens and signs proxy session tokens.
package auth

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/store/vault"
)

// Token kinds: how the value is sent on a request.
const (
	KindBearer = "Bearer"
	KindAPIKey = "x-api-key"
	KindHeader = "header"
)

// Credential sources and identities recorded on a Token.
const (
	SourceVault   = "vault"
	SourceEnv     = "env"
	SourceCommand = "command"
	SourceCLI     = "cli"
	SourceMint    = "mint"
	SourceNone    = "none"

	IdentityUser = "user"
	IdentitySP   = "sp"
)

const (
	// DefaultSkew is how long before expiry a cached token stops being served.
	DefaultSkew = time.Minute
	// commandTTL is the cache life of an auth command's output.
	commandTTL     = 5 * time.Minute
	commandTimeout = 30 * time.Second
)

var (
	// ErrNoCredential means no source holds a value for the login.
	ErrNoCredential = errors.New("no credential stored")
	// ErrNeedsLogin means only an interactive sign-in can restore the login.
	ErrNeedsLogin = errors.New("interactive login required")
)

// Token is one usable credential; Value is secret and must never be logged (use Fingerprint).
type Token struct {
	Value      string
	Kind       string
	HeaderName string
	Prefix     string
	ExpiresAt  time.Time
	Source     string
	Identity   string
	Exposure   reach.Exposure
	Binding    reach.AccountBinding
	mintedMono time.Time     // in-process monotonic anchor for dual-clock expiry across sleep/wake jumps
	ttl        time.Duration // nominal lifetime from mintedMono
}

func (t *Token) stampExpiry(now, expiresAt time.Time) {
	t.ExpiresAt = expiresAt
	if !expiresAt.IsZero() && !now.IsZero() {
		if ttl := expiresAt.Sub(now); ttl > 0 {
			t.mintedMono, t.ttl = now, ttl
		}
	}
}

// VerifyBinding ensures a bound token matches its target provider, profile, and host URL before send.
func (t Token) VerifyBinding(provider route.ProviderID, profile route.ProfileID, hostURL string) error {
	if t.Binding.Provider == "" && t.Binding.Profile == "" {
		return nil
	}
	if !t.Binding.Matches(provider, profile, hostURL) {
		return fmt.Errorf("auth: token bound to %s/%s (%s) cannot be used for %s/%s (%s)",
			t.Binding.Provider, t.Binding.Profile, t.Binding.HostURL, provider, profile, hostURL)
	}
	return nil
}

// Valid checks both wall-clock ExpiresAt and monotonic elapsed TTL so sleep/wake clock jumps cannot serve stale tokens.
func (t Token) Valid(now time.Time, skew time.Duration) bool {
	if !t.ExpiresAt.IsZero() && !now.Add(skew).Before(t.ExpiresAt) {
		return false
	}
	if !t.mintedMono.IsZero() && t.ttl > 0 {
		if elapsed := now.Sub(t.mintedMono); elapsed >= 0 && elapsed+skew >= t.ttl {
			return false
		}
	}
	return true
}

// Apply sets the credential header on req; an empty Value sets nothing.
func (t Token) Apply(req *http.Request) {
	if t.Value == "" {
		return
	}
	switch t.Kind {
	case KindAPIKey:
		req.Header.Set("x-api-key", t.Value)
	case KindHeader:
		val := t.Value
		if t.Prefix != "" {
			val = t.Prefix + " " + val
		}
		req.Header.Set(t.HeaderName, val)
	default:
		req.Header.Set("Authorization", "Bearer "+t.Value)
	}
}

// Acquirer resolves a profile's credential for all six auth kinds; it never refuses a profile by scope.
type Acquirer struct {
	open    Opener
	vault   *handle // set only on the per-call copy from bound
	http    *http.Client
	cache   *Cache
	now     func() time.Time
	getenv  func(string) string
	cfgPath func() (string, error)
}

// NewAcquirer wires the credential sources; a nil vault limits them to env, commands and ~/.databrickscfg.
func NewAcquirer(v *vault.Store, httpClient *http.Client) *Acquirer {
	if httpClient == nil {
		httpClient = defaultAuthClient(v)
	}
	return &Acquirer{
		open: fixedOpener(v), http: httpx.WithSameOriginRedirects(httpClient), cache: NewCache(v, DefaultSkew),
		now: time.Now, getenv: os.Getenv,
		cfgPath: DatabricksConfigPath,
	}
}

// Cache exposes the token cache so a caller can drop a login after an upstream rejection.
func (a *Acquirer) Cache() *Cache { return a.cache }

// Opening returns a copy that opens the vault through open per access and shares this Acquirer's tokens and backoffs.
func (a *Acquirer) Opening(open Opener) *Acquirer {
	next := *a
	next.open, next.vault, next.cache = open, nil, a.cache.opening(open)
	return &next
}

// bound returns a copy whose reads share one vault handle for this call; done closes whatever it left open.
func (a *Acquirer) bound() (*Acquirer, func()) {
	next := *a
	next.vault = &handle{open: a.open}
	next.cache = a.cache.bound(next.vault)
	return &next, next.vault.drop
}

// Acquire returns the credential strictly for profile's auth kind; profile.Auth wins over provider.Auth.
func (a *Acquirer) Acquire(
	ctx context.Context, provider registry.ProviderSpec, profile registry.ProfileSpec,
) (Token, error) {
	return a.acquire(ctx, provider, profile)
}

// AcquireExact acquires strictly for profile.Auth without substituting another auth lane.
func (a *Acquirer) AcquireExact(
	ctx context.Context, provider registry.ProviderSpec, profile registry.ProfileSpec,
) (Token, error) {
	return a.acquire(ctx, provider, profile)
}

// AcquireForAuth resolves a specific auth lane on profile, matching its typed principal when kind is non-empty.
func (a *Acquirer) AcquireForAuth(
	ctx context.Context, provider registry.ProviderSpec, profile registry.ProfileSpec, kind reach.AuthKind,
) (Token, error) {
	if kind == "" {
		return a.AcquireExact(ctx, provider, profile)
	}
	for _, p := range profile.Principals(provider) {
		if p.Auth == kind {
			return a.AcquireExact(ctx, provider, p)
		}
	}
	target := profile.Clone()
	target.Auth = kind
	return a.AcquireExact(ctx, provider, target)
}

func (a *Acquirer) acquire(
	ctx context.Context, provider registry.ProviderSpec, profile registry.ProfileSpec,
) (Token, error) {
	a, done := a.bound()
	defer done()
	profile = withParent(provider, profile)
	var tok Token
	var err error
	switch profile.Auth {
	case reach.AuthNone:
		tok = Token{Source: SourceNone, Exposure: reach.ExposureNone}
	case reach.AuthKey, reach.AuthPAT:
		tok, err = a.static(ctx, provider, profile)
	case reach.AuthM2M:
		tok, err = a.m2m(ctx, provider, profile)
	case reach.AuthOAuth:
		tok, err = a.oauth(ctx, provider, profile)
	case reach.AuthCLI:
		tok, err = a.cli(ctx, provider, profile)
	default:
		return Token{}, fmt.Errorf("auth: %s: unknown auth kind %q", profile.Login(), profile.Auth)
	}
	if err != nil {
		return tok, err
	}
	tok.Binding = buildTokenBinding(profile, tok)
	return tok, nil
}

func buildTokenBinding(profile registry.ProfileSpec, tok Token) reach.AccountBinding {
	host := firstNonEmpty(
		strings.TrimSpace(profile.WorkspaceHost),
		strings.TrimSpace(profile.Endpoint.Host),
		strings.TrimSpace(profile.BaseURL),
		strings.TrimSpace(profile.Endpoint.BaseURL),
	)
	return reach.AccountBinding{
		Provider: profile.Provider,
		Profile:  profile.ID,
		HostURL:  host,
		Auth: reach.AccountAuth{
			Kind:      profile.Auth,
			Health:    reach.HealthOK,
			Source:    tok.Source,
			Identity:  tok.Identity,
			ExpiresAt: tok.ExpiresAt,
		},
	}
}

// withParent fills the fields a hand-built profile may lack; registry lookups already carry them.
func withParent(provider registry.ProviderSpec, profile registry.ProfileSpec) registry.ProfileSpec {
	if profile.Provider == "" {
		profile.Provider = provider.ID
	}
	if profile.ID == "" {
		profile.ID = route.ProfileID(provider.ID)
	}
	if profile.Auth == "" {
		profile.Auth = cmp.Or(reach.AuthKind(profile.AuthSpec.Kind), provider.Auth, reach.AuthKind(provider.AuthSpec.Kind))
	}
	if profile.BaseURL == "" {
		profile.BaseURL = provider.BaseURL
	}
	return profile
}

// static resolves a key or PAT in source order: env, vault, then the provider's auth command.
func (a *Acquirer) static(
	ctx context.Context, provider registry.ProviderSpec, profile registry.ProfileSpec,
) (Token, error) {
	eff := provider.EffectiveAuth(profile)
	if profile.Auth == reach.AuthPAT && eff.PAT != nil && eff.PAT.Disabled {
		return Token{}, fmt.Errorf("auth: %s: pat disabled: %w", profile.Login(), ErrNoCredential)
	}
	token := newToken(provider, profile, IdentityUser)
	names := staticNames(provider, profile)
	for _, name := range names {
		if value := a.getenv(name); value != "" {
			token.Value, token.Source = value, SourceEnv
			return token, nil
		}
	}
	value, found, err := a.vaultFirst(ctx, names...)
	if err != nil {
		return Token{}, fmt.Errorf("auth: %s: %w", profile.Login(), err)
	}
	if found {
		token.Value, token.Source = value, SourceVault
		return token, nil
	}
	if len(eff.AuthCommand) == 0 {
		looked := strings.Join(names, ", ")
		return Token{}, fmt.Errorf("auth: %s: %w (looked for %s)", profile.Login(), ErrNoCredential, looked)
	}
	slot := Slot{Auth: profile.Auth, Bind: "command"}
	return a.cache.Do(ctx, profile.Login(), slot, func(ctx context.Context) (Token, error) {
		out, err := runAuthCommand(ctx, eff.AuthCommand)
		if err != nil {
			return Token{}, fmt.Errorf("auth: %s: %w", profile.Login(), err)
		}
		if out == "" {
			return Token{}, fmt.Errorf("auth: %s: auth command printed nothing: %w", profile.Login(), ErrNoCredential)
		}
		now := a.now()
		token.Value, token.Source = out, SourceCommand
		token.stampExpiry(now, now.Add(commandTTL))
		return token, nil
	})
}

// staticNames lists the env and vault names of a key or PAT: typed PAT ref, explicit secret_ref, legacy, canonical.
func staticNames(provider registry.ProviderSpec, profile registry.ProfileSpec) []string {
	eff := provider.EffectiveAuth(profile)
	var names []string
	add := func(raw string) {
		if name := cleanSecretRef(raw); name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	if profile.Auth == reach.AuthPAT {
		if profile.AuthSpec.PAT != nil && !profile.AuthSpec.PAT.Disabled {
			add(profile.AuthSpec.PAT.SecretRef)
		}
		if eff.PAT != nil && !eff.PAT.Disabled {
			add(eff.PAT.SecretRef)
		}
	}
	add(eff.SecretRef)
	add(profile.SecretName)
	add(registry.SecretName(profile.Provider, profile.ID, strings.ToUpper(cmp.Or(eff.Kind, string(profile.Auth)))))
	return names
}

func cleanSecretRef(s string) string {
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "@secret:"))
}

// accountToken runs the provider's account command for a profile bound to an account; ok is false when unbound.
func (a *Acquirer) accountToken(
	ctx context.Context, provider registry.ProviderSpec, profile registry.ProfileSpec, token Token,
) (Token, bool, error) {
	account := strings.TrimSpace(profile.Account)
	acctCmd := provider.EffectiveAuth(profile).AccountCommand
	if account == "" || len(acctCmd) == 0 {
		return Token{}, false, nil
	}
	if strings.HasPrefix(account, "-") {
		return Token{}, true, fmt.Errorf("auth: %s: account %q would be read as a flag", profile.Login(), account)
	}
	argv := make([]string, len(acctCmd))
	for i, arg := range acctCmd {
		argv[i] = strings.ReplaceAll(arg, "{account}", account)
	}
	slot := Slot{Auth: profile.Auth, Bind: "account:" + account}
	bound, err := a.cache.Do(ctx, profile.Login(), slot, func(ctx context.Context) (Token, error) {
		out, err := runAuthCommand(ctx, argv)
		if err == nil && out == "" {
			err = ErrNoCredential
		}
		if err != nil {
			return Token{}, fmt.Errorf("auth: %s: account %q: %w", profile.Login(), account, err)
		}
		now := a.now()
		token.Value, token.Source = out, SourceCommand
		token.stampExpiry(now, now.Add(commandTTL))
		return token, nil
	})
	return bound, true, err
}

// cli reports the agent's own sign-in: its account's token, a stored headless token, else the status command.
func (a *Acquirer) cli(
	ctx context.Context, provider registry.ProviderSpec, profile registry.ProfileSpec,
) (Token, error) {
	eff := provider.EffectiveAuth(profile)
	token := newToken(provider, profile, IdentityUser)
	bound, isBound, err := a.accountToken(ctx, provider, profile, token)
	if isBound && err == nil {
		return bound, nil
	}
	if isBound { // a generic token names no account; it is used, and the account's own failure is shown
		slog.Warn("auth: account token unavailable, using the provider's generic sources", "error", err)
	}
	// A profile naming its own secret never falls back to the provider's key: that is another account's credential.
	name := cleanSecretRef(cmp.Or(eff.SecretRef, profile.SecretName, provider.EnvKey))
	if value := a.getenv(name); value != "" {
		token.Value, token.Source = value, SourceEnv
		return token, nil
	}
	value, found, err := a.vaultFirst(ctx, name)
	if err != nil {
		return Token{}, fmt.Errorf("auth: %s: %w", profile.Login(), err)
	}
	if found {
		token.Value, token.Source = value, SourceVault
		return token, nil
	}
	token.Source, token.Exposure = SourceCLI, reach.ExposureNone
	if len(eff.AuthCommand) == 0 {
		return token, nil
	}
	token.ExpiresAt = a.now().Add(commandTTL)
	// The status command's output is discarded: it may contain account details or tokens.
	slot := Slot{Auth: reach.AuthCLI, Bind: "cli-status"}
	return a.cache.Do(ctx, profile.Login(), slot, func(ctx context.Context) (Token, error) {
		if _, err := runAuthCommand(ctx, eff.AuthCommand); err != nil {
			return Token{}, fmt.Errorf("auth: %s: cli sign-in check: %w: %w", profile.Login(), err, ErrNeedsLogin)
		}
		return token, nil
	})
}

// vaultFirst returns the first stored secret among names; absence is not an error, a locked vault is.
func (a *Acquirer) vaultFirst(ctx context.Context, names ...string) (string, bool, error) {
	store, err := a.vault.get(ctx, false)
	if err != nil || store == nil {
		return "", false, err
	}
	for _, name := range names {
		if name == "" {
			continue
		}
		value, err := store.GetSecret(ctx, name)
		if errors.Is(err, vault.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", false, fmt.Errorf("read vault secret %q: %w", name, err)
		}
		if value != "" {
			return value, true, nil
		}
	}
	return "", false, nil
}

// newToken sets the header style from EffectiveAuth (or legacy options), falling back to x-api-key for Anthropic keys.
func newToken(provider registry.ProviderSpec, profile registry.ProfileSpec, identity string) Token {
	eff := provider.EffectiveAuth(profile)
	token := Token{Kind: KindBearer, Identity: identity, Exposure: reach.ExposureRealCredential}
	header := cmp.Or(eff.Header, optionString("header", profile.Options, provider.Options))
	prefix := eff.Prefix
	kind := reach.AuthKind(cmp.Or(eff.Kind, string(profile.Auth)))
	switch {
	case strings.EqualFold(header, KindAPIKey):
		token.Kind = KindAPIKey
	case strings.EqualFold(header, "Authorization") && prefix != "" && !strings.EqualFold(prefix, KindBearer):
		token.Kind, token.HeaderName, token.Prefix = KindHeader, "Authorization", prefix
	case header != "" && !strings.EqualFold(header, KindBearer) && !strings.EqualFold(header, "Authorization"):
		token.Kind, token.HeaderName, token.Prefix = KindHeader, header, prefix
	case header == "" && provider.Wire == route.WireAnthropic && kind == reach.AuthKey:
		token.Kind = KindAPIKey
	case header == "" && provider.Wire == route.WireGemini && kind == reach.AuthKey:
		token.Kind, token.HeaderName = KindHeader, "x-goog-api-key"
	}
	return token
}

// optionString returns the first non-empty string option under key, profile options before provider options.
func optionString(key string, options ...map[string]any) string {
	for _, set := range options {
		if value, ok := set[key].(string); ok && value != "" {
			return value
		}
	}
	return ""
}

// runAuthCommand returns the first stdout line; stderr and stdout never enter the error text.
func runAuthCommand(ctx context.Context, command []string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	result, err := proc.Run(ctx, proc.Spec{Name: command[0], Args: command[1:]})
	if err != nil {
		return "", fmt.Errorf("auth command %q: %w", command[0], err)
	}
	if result.ExitCode != 0 {
		return "", fmt.Errorf("auth command %q exited %d", command[0], result.ExitCode)
	}
	line, _, _ := bytes.Cut(bytes.TrimSpace(result.Stdout), []byte("\n"))
	return strings.TrimSpace(string(line)), nil
}
