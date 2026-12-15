// Package upstream sends one translated request to one provider login and classifies what comes back.
package upstream

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
)

// maxErrorBody bounds how much of a failed upstream reply is read for classification.
const maxErrorBody = 64 * 1024

// defaultStreamTimeout bounds header wait and per-chunk SSE inactivity without capping total stream duration.
const defaultStreamTimeout = 5 * time.Minute

// Credentials acquires a profile's credential; *auth.Acquirer satisfies it.
type Credentials interface {
	Acquire(ctx context.Context, provider registry.ProviderSpec, profile registry.ProfileSpec) (auth.Token, error)
}

// exactCredentials is implemented by *auth.Acquirer to resolve one auth lane without mutating caller profiles.
type exactCredentials interface {
	AcquireForAuth(
		ctx context.Context, provider registry.ProviderSpec, profile registry.ProfileSpec, kind reach.AuthKind,
	) (auth.Token, error)
}

// Profiles looks up registry rows; *registry.Registry satisfies it.
type Profiles interface {
	Profile(provider route.ProviderID, profile route.ProfileID) (registry.ProviderSpec, registry.ProfileSpec, bool)
}

// Forgetter drops a cached minted token so the next Acquire re-mints; nil disables re-minting.
type Forgetter func(ctx context.Context, login route.LoginID) error

// AuthForgetter drops one auth lane's cached token on a login so a replay re-mints only that principal.
type AuthForgetter func(ctx context.Context, login route.LoginID, auth reach.AuthKind) error

// Request is one send to one target; Body is already in the target's wire.
type Request struct {
	Target route.Resolved
	Body   []byte
	Header http.Header // client headers; only the forwardable ones are copied
	Stream bool
	// Profiles, when set, resolves this send's registry row instead of Options.Profiles (one snapshot per request).
	Profiles Profiles
}

// Response is a 2xx upstream reply; the caller owns Body and must close it.
type Response struct {
	StatusCode int
	Header     http.Header
	Body       io.ReadCloser
}

// Options wires a Caller; zero HTTP builds an httpx client with CA bundle, proxy routing, and 5m inactivity timeout.
type Options struct {
	HTTP       *http.Client
	Creds      Credentials
	Profiles   Profiles
	Forget     Forgetter
	ForgetAuth AuthForgetter
	Now        func() time.Time
}

// Caller reaches provider logins over HTTP; it is safe for concurrent use.
type Caller struct {
	http       *http.Client
	http1      *http.Client // HTTP/1.1 only; selected when EndpointSpec.HTTPVersion == "1.1"
	creds      Credentials
	profiles   Profiles
	forget     Forgetter
	forgetAuth AuthForgetter
	now        func() time.Time
	static     sync.Map // route.LoginID -> bool: the last credential Do sent came from a static source (D11)
}

// NewCaller builds a Caller; credentials and profiles are required.
func NewCaller(opts Options) (*Caller, error) {
	if opts.Creds == nil || opts.Profiles == nil {
		return nil, errors.New("upstream: caller needs credentials and profiles")
	}
	http1 := opts.HTTP
	if opts.HTTP == nil {
		proxyOpts := defaultProxyOptions()
		opts.HTTP = httpx.NewClient(httpx.Options{
			ResponseHeaderTimeout: defaultStreamTimeout,
			Proxy:                 proxyOpts,
		})
		http1 = httpx.NewClient(httpx.Options{
			ResponseHeaderTimeout: defaultStreamTimeout,
			Proxy:                 proxyOpts,
			HTTP1:                 true,
		})
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Caller{
		http: httpx.WithSameOriginRedirects(opts.HTTP), http1: httpx.WithSameOriginRedirects(http1), creds: opts.Creds,
		profiles: opts.Profiles, forget: opts.Forget, forgetAuth: opts.ForgetAuth, now: opts.Now,
	}, nil
}

func defaultProxyOptions() httpx.ProxyOptions {
	opts := httpx.ProxyOptions{
		CABundlePath:      defaultCABundlePath(),
		NoProxy:           firstEnv("NO_PROXY", "no_proxy"),
		InactivityTimeout: defaultStreamTimeout,
	}
	remote := strings.TrimSpace(os.Getenv("CLAUDE_CODE_REMOTE_PROXY"))
	if strings.EqualFold(remote, "tailnet_exit") {
		return opts
	}
	opts.ProxyURL = cmp.Or(
		remote,
		firstEnv("ALL_PROXY", "all_proxy", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"),
	)
	return opts
}

func defaultCABundlePath() string {
	bundle := paths.CABundle()
	if bundle == "" {
		return ""
	}
	info, err := os.Stat(bundle)
	if err != nil || info.IsDir() {
		return ""
	}
	return bundle
}

func firstEnv(keys ...string) string {
	for _, key := range keys {
		if val := strings.TrimSpace(os.Getenv(key)); val != "" {
			return val
		}
	}
	return ""
}

// Do sends req; a non-2xx reply or transport failure returns a *CallError and no Response.
func (c *Caller) Do(ctx context.Context, req Request) (*Response, error) {
	t := req.Target
	profiles := cmp.Or(req.Profiles, c.profiles)
	provider, profile, ok := profiles.Profile(t.Provider, t.Profile)
	if !ok {
		return nil, targetError(t, ErrAuth, "no_profile", "no registry row for "+string(t.Login), nil)
	}
	token, err := c.acquireToken(ctx, provider, profile, reach.AuthKind(t.PrincipalAuth()))
	if err != nil {
		return nil, targetError(t, ErrAuth, "no_credential", "", err)
	}
	authKind := cmp.Or(reach.AuthKind(t.PrincipalAuth()), profile.Auth, provider.Auth)
	c.static.Store(t.Login, staticCredential(authKind, token.Source))
	eff := effectiveEndpoint(t, provider, profile)
	targetHost := cmp.Or(profile.WorkspaceHost, profile.BaseURL, eff.Host)
	if err := token.VerifyBinding(provider.ID, profile.ID, targetHost); err != nil {
		return nil, targetError(t, ErrAuth, "binding_mismatch", "", err)
	}
	if err := gatewayEndpoint(t, provider, profile); err != nil {
		return nil, targetError(t, ErrUsage, "endpoint", "", err)
	}
	base, err := registry.Endpoint(t, provider, profile)
	if err != nil {
		return nil, targetError(t, ErrUsage, "endpoint", "", err)
	}
	endpointURL := base + WirePath(t.Wire, t.Model, req.Stream)
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, bytes.NewReader(req.Body))
	if err != nil {
		return nil, targetError(t, ErrUsage, "endpoint", "invalid request endpoint", nil)
	}
	applyRequestHeaders(hreq.Header, req.Header, eff, req.Stream)
	token.Apply(hreq)
	return c.send(c.clientFor(eff.HTTPVersion), hreq, t)
}

func (c *Caller) acquireToken(
	ctx context.Context, provider registry.ProviderSpec, profile registry.ProfileSpec, kind reach.AuthKind,
) (auth.Token, error) {
	if kind != "" {
		if exact, ok := c.creds.(exactCredentials); ok {
			return exact.AcquireForAuth(ctx, provider, profile, kind)
		}
		profile = selectPrincipal(provider, profile, kind)
	}
	return c.creds.Acquire(ctx, provider, profile)
}

func selectPrincipal(
	provider registry.ProviderSpec, profile registry.ProfileSpec, kind reach.AuthKind,
) registry.ProfileSpec {
	for _, p := range profile.Principals(provider) {
		if p.Auth == kind {
			return p
		}
	}
	cloned := profile.Clone()
	cloned.Auth = kind
	cloned.AuthSpec.Kind = string(kind)
	return cloned
}

func hasGatewayProviderEndpoint(provider registry.ProviderSpec) bool {
	return provider.GatewayEndpoint.BaseURL != "" || provider.Surface == route.SurfaceGateway
}

func effectiveEndpoint(t route.Resolved, provider registry.ProviderSpec, profile registry.ProfileSpec) route.EndpointSpec {
	hopEp := t.EndpointInfo()
	eff := provider.EffectiveEndpoint(profile)
	if t.Surface == route.SurfaceGateway && hasGatewayProviderEndpoint(provider) && t.Endpoint == "" && hopEp.BaseURL == "" {
		eff = provider.EffectiveGatewayEndpoint(profile)
	}
	return eff.Merge(hopEp)
}

// gatewayEndpoint refuses a gateway hop with no endpoint of its own; it would otherwise reach the serving path.
func gatewayEndpoint(t route.Resolved, provider registry.ProviderSpec, profile registry.ProfileSpec) error {
	if t.Surface != route.SurfaceGateway {
		return nil
	}
	ep := t.EndpointInfo()
	if ep.BaseURL == "" && hasGatewayProviderEndpoint(provider) {
		ep = provider.EffectiveGatewayEndpoint(profile).Merge(ep)
	}
	switch {
	case ep.BaseURL == "":
		return fmt.Errorf("gateway hop %s has no endpoint_spec.base_url", t.Login)
	case ep.WirePaths[t.Wire] == "":
		return fmt.Errorf("gateway hop %s has no endpoint_spec.wire_paths entry for wire %q", t.Login, t.Wire)
	}
	return nil
}

func applyRequestHeaders(dst, src http.Header, eff route.EndpointSpec, stream bool) {
	copyForwardable(dst, src)
	applyHeadersDrop(dst, eff.HeadersDrop)
	applyHeadersAdd(dst, eff.HeadersAdd)
	dst.Set("Content-Type", "application/json")
	if stream {
		dst.Set("Accept", "text/event-stream")
	}
}

// clientFor selects the HTTP/1.1 transport when the row's EndpointSpec requests "1.1".
func (c *Caller) clientFor(httpVersion string) *http.Client {
	if httpVersion == "1.1" {
		return c.http1
	}
	return c.http
}

// DoBuffered sends req and reads the whole 2xx body, bounded by limit bytes.
func (c *Caller) DoBuffered(ctx context.Context, req Request, limit int64) ([]byte, http.Header, error) {
	resp, err := c.Do(ctx, req)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		ce := AsCallError(err)
		ce.stampTarget(req.Target)
		return nil, resp.Header, ce
	}
	if int64(len(data)) > limit {
		return nil, resp.Header, targetError(req.Target, ErrUpstream, "too_large", "", nil)
	}
	return data, resp.Header, nil
}

// Remint drops the cached token of login so the next Do mints a fresh one; false means no re-mint is possible.
// A static credential is never re-minted: the replay would send the same refused value (D11).
func (c *Caller) Remint(ctx context.Context, login route.LoginID) bool {
	if c.forget == nil {
		return false
	}
	if static, ok := c.static.Load(login); ok && static.(bool) {
		return false
	}
	return c.forget(ctx, login) == nil
}

// RemintTarget drops only t's auth principal token when ForgetAuth is wired, falling back to login-wide Remint.
func (c *Caller) RemintTarget(ctx context.Context, t route.Resolved) bool {
	if kind := reach.AuthKind(t.PrincipalAuth()); kind != "" && c.forgetAuth != nil {
		if kind != reach.AuthOAuth && kind != reach.AuthM2M {
			if static, ok := c.static.Load(t.Login); ok && static.(bool) {
				return false
			}
		}
		return c.forgetAuth(ctx, t.Login, kind) == nil
	}
	return c.Remint(ctx, t.Login)
}

// staticCredential reports a key or PAT read from the process env or a sealed vault entry; OAuth and M2M tokens
// (even one sealed in the vault) and an auth command's output can change on a fresh acquire.
func staticCredential(kind reach.AuthKind, source string) bool {
	if kind == reach.AuthOAuth || kind == reach.AuthM2M {
		return false
	}
	return source == auth.SourceEnv || source == auth.SourceVault
}

func (c *Caller) send(client *http.Client, hreq *http.Request, t route.Resolved) (*Response, error) {
	resp, err := client.Do(hreq)
	if err != nil {
		ce := ClassifyTransport(httpx.SafeError(err))
		ce.stampTarget(t)
		return nil, ce
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return &Response{StatusCode: resp.StatusCode, Header: resp.Header, Body: resp.Body}, nil
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	now := c.now()
	ce := ClassifyForSurface(resp.StatusCode, body, resp.Header, t.Surface, now)
	ce.stampTarget(t)
	ce.Gateway = ReadGatewayForTarget(t.Provider, t.Surface, resp.Header, now)
	return nil, ce
}

// forwardHeaders are client headers that change upstream behaviour without carrying a credential.
var forwardHeaders = []string{
	"anthropic-version",
	"anthropic-beta",
	"openai-beta",
	"user-agent",
	"databricks-ai-gateway-request-tags",
	"databricks-model-provider-service",
}

// applyHeadersDrop deletes bare header names or removes comma-separated tokens given as "header:token".
func applyHeadersDrop(h http.Header, drops []string) {
	tokensByHeader := map[string]map[string]bool{}
	for _, entry := range drops {
		name, tok, hasTok := strings.Cut(entry, ":")
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if !hasTok {
			h.Del(name)
			continue
		}
		key := http.CanonicalHeaderKey(name)
		if tokensByHeader[key] == nil {
			tokensByHeader[key] = map[string]bool{}
		}
		tokensByHeader[key][strings.TrimSpace(tok)] = true
	}
	for key, banned := range tokensByHeader {
		dropHeaderTokens(h, key, banned)
	}
}

func dropHeaderTokens(h http.Header, key string, banned map[string]bool) {
	var kept []string
	for _, v := range h.Values(key) {
		for tok := range strings.SplitSeq(v, ",") {
			if tok = strings.TrimSpace(tok); tok != "" && !headerTokenBanned(tok, banned) {
				kept = append(kept, tok)
			}
		}
	}
	h.Del(key)
	if len(kept) > 0 {
		h.Set(key, strings.Join(kept, ","))
	}
}

func headerTokenBanned(tok string, banned map[string]bool) bool {
	if banned[tok] {
		return true
	}
	for pat := range banned {
		if prefix, ok := strings.CutSuffix(pat, "*"); ok && strings.HasPrefix(tok, prefix) {
			return true
		}
	}
	return false
}

func applyHeadersAdd(h http.Header, adds map[string]string) {
	for name, value := range adds {
		if strings.EqualFold(name, "anthropic-beta") {
			for tok := range strings.SplitSeq(value, ",") {
				if tok = strings.TrimSpace(tok); tok != "" {
					addBeta(h, tok)
				}
			}
			continue
		}
		h.Set(name, value)
	}
}

// addBeta keeps the client's betas and sends them with beta on one header line.
func addBeta(h http.Header, beta string) {
	kept := []string{beta}
	for _, v := range h.Values("anthropic-beta") {
		for b := range strings.SplitSeq(v, ",") {
			if b = strings.TrimSpace(b); b != "" && b != beta {
				kept = append(kept, b)
			}
		}
	}
	h.Set("anthropic-beta", strings.Join(kept, ","))
}

func copyForwardable(dst, src http.Header) {
	for _, name := range forwardHeaders {
		for _, v := range src.Values(name) {
			dst.Add(name, v)
		}
	}
	if dst.Get("anthropic-version") == "" {
		dst.Set("anthropic-version", "2023-06-01")
	}
}

// WirePath is the path appended to a base URL; OpenAI-style bases already carry their version segment.
func WirePath(wire route.Wire, model route.ModelID, stream bool) string {
	switch wire {
	case route.WireAnthropic:
		return "/v1/messages"
	case route.WireResponses:
		return "/responses"
	case route.WireGemini:
		if stream {
			return "/models/" + url.PathEscape(string(model)) + ":streamGenerateContent?alt=sse"
		}
		return "/models/" + url.PathEscape(string(model)) + ":generateContent"
	case route.WireInvocations:
		return "/" + url.PathEscape(string(model)) + "/invocations"
	}
	return "/chat/completions"
}
