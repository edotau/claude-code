package auth

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/store/vault"
)

const (
	// databricksCLIClient is the vendor's public OAuth client id and its registered loopback port range.
	databricksCLIClient = "databricks-cli"
	// DatabricksCLIPort is the first loopback port the vendor client's redirect URL registers.
	DatabricksCLIPort = 8020

	proactiveRefreshWindow = 5 * time.Minute
	gracefulMinValidity    = 30 * time.Second
	// signInRest rests a refused refresh token so the endpoint is not retried for an hour or until sign-in.
	signInRest    = time.Hour
	callbackGrace = 2 * time.Second
)

// PKCE is one proof-key pair (RFC 7636, S256); Verifier is secret until the code exchange.
type PKCE struct {
	Verifier  string
	Challenge string
	Method    string
}

// GeneratePKCE draws a 32-byte verifier from crypto/rand and derives its S256 challenge.
func GeneratePKCE() (PKCE, error) {
	verifier, err := randomText(32)
	if err != nil {
		return PKCE{}, fmt.Errorf("auth: generate pkce verifier: %w", err)
	}
	sum := sha256.Sum256([]byte(verifier))
	return PKCE{Verifier: verifier, Challenge: base64.RawURLEncoding.EncodeToString(sum[:]), Method: "S256"}, nil
}

// OAuthConfig describes one authorization-code endpoint pair for a public client.
type OAuthConfig struct {
	AuthURL  string
	TokenURL string
	ClientID string
	Scopes   []string
	GroupID  string
	Host     string
	// RedirectPort is the loopback port to listen on; 0 picks a free one (or 8020..8040 for databricks-cli).
	RedirectPort int
	// ExplicitPort pins RedirectPort so a busy port fails immediately instead of scanning fallback ports.
	ExplicitPort bool
	// RedirectURL overrides the default "http://127.0.0.1:<port>/callback" for clients with a fixed one.
	RedirectURL string
}

// SealedOAuth is the vault payload of an oauth login; Exp is the access token's unix expiry.
type SealedOAuth struct {
	Refresh string `json:"refresh,omitempty"`
	Access  string `json:"access,omitempty"`
	Sealed  int64  `json:"sealed,omitempty"`
	Exp     int64  `json:"exp,omitempty"`
}

// Login runs the interactive PKCE flow and seals the result; open receives the URL the user must visit.
func (a *Acquirer) Login(
	ctx context.Context, provider registry.ProviderSpec, profile registry.ProfileSpec, open func(authURL string) error,
) (Token, error) {
	return a.LoginPaste(ctx, provider, profile, open, nil)
}

// LoginPaste is Login that also reads the redirected URL (or bare code) from paste; the first reply wins.
func (a *Acquirer) LoginPaste(
	ctx context.Context, provider registry.ProviderSpec, profile registry.ProfileSpec,
	open func(authURL string) error, paste io.Reader,
) (Token, error) {
	a, done := a.bound()
	defer done()
	profile = withParent(provider, profile)
	if eff := provider.EffectiveAuth(profile); eff.U2M != nil && eff.U2M.Disabled {
		return Token{}, fmt.Errorf("auth: %s: u2m disabled: %w", profile.Login(), ErrNoCredential)
	}
	cfg, err := a.resolveLoginOAuthConfig(ctx, provider, profile)
	if err != nil {
		return Token{}, fmt.Errorf("auth: %s: %w", profile.Login(), err)
	}
	a.vault.drop()
	reply, err := a.authorize(ctx, cfg, open, paste)
	if err != nil {
		return Token{}, fmt.Errorf("auth: %s: oauth login: %w", profile.Login(), err)
	}
	sealed := a.sealedFrom(reply, "")
	if err := a.sealOAuth(ctx, profile, sealed); err != nil {
		return Token{}, err
	}
	if err := a.cache.Forget(ctx, profile.Login(), Slot{Auth: reach.AuthOAuth}); err != nil {
		return Token{}, err
	}
	a.cache.clearForgot(ctx, profile.Login(), reach.AuthOAuth)
	return oauthToken(provider, profile, sealed), nil
}

// ForgetOAuth clears cached OAuth tokens and sign-in holds for profile so preflight can try one fresh refresh.
func (a *Acquirer) ForgetOAuth(ctx context.Context, profile registry.ProfileSpec) error {
	a, done := a.bound()
	defer done()
	return a.cache.Forget(ctx, profile.Login(), Slot{Auth: reach.AuthOAuth})
}

// oauth serves the sealed access token while at least 5m remains, else rotates it with the refresh token.
func (a *Acquirer) oauth(
	ctx context.Context, provider registry.ProviderSpec, profile registry.ProfileSpec,
) (Token, error) {
	if eff := provider.EffectiveAuth(profile); eff.U2M != nil && eff.U2M.Disabled {
		return Token{}, fmt.Errorf("auth: %s: u2m disabled: %w", profile.Login(), ErrNoCredential)
	}
	login := profile.Login()
	slot := Slot{Auth: reach.AuthOAuth, Bind: "oauth", LoginHold: signInRest, Skew: proactiveRefreshWindow}
	return a.cache.Do(ctx, login, slot, func(ctx context.Context) (Token, error) {
		sealed, err := a.readOAuth(ctx, profile, false)
		if err != nil {
			return Token{}, err
		}
		since := forceRefreshSince(ctx)
		token := oauthToken(provider, profile, sealed)
		if sealed.liveWithin(token, a.now(), proactiveRefreshWindow) && (since == 0 || sealed.Sealed > since) {
			return token, nil
		}
		return a.refreshOAuth(ctx, provider, profile)
	})
}

// liveWithin reports whether the sealed access token has at least window remaining before expiry.
func (s SealedOAuth) liveWithin(token Token, now time.Time, window time.Duration) bool {
	return s.Access != "" && s.Exp != 0 && token.Valid(now, window)
}

// refreshOAuth holds the vault's write lock from re-read to seal so two processes never spend one refresh token.
func (a *Acquirer) refreshOAuth(
	ctx context.Context, provider registry.ProviderSpec, profile registry.ProfileSpec,
) (Token, error) {
	login := profile.Login()
	sealed, err := a.readOAuth(ctx, profile, true)
	if err != nil {
		return Token{}, err
	}
	since := forceRefreshSince(ctx)
	token := oauthToken(provider, profile, sealed)
	if sealed.liveWithin(token, a.now(), proactiveRefreshWindow) && (since == 0 || sealed.Sealed > since) {
		return token, nil // another process rotated it while this one waited for the lock
	}
	if sealed.Refresh == "" {
		return Token{}, fmt.Errorf("auth: %s: no refresh token: %w", login, ErrNeedsLogin)
	}
	cfg, err := oauthConfig(provider, profile)
	if err != nil {
		return Token{}, fmt.Errorf("auth: %s: %w", login, err)
	}
	reply, err := a.postRefreshToken(ctx, provider, profile, cfg, sealed.Refresh)
	if err != nil {
		rerr := refreshError(err)
		if ctx.Err() == nil && since == 0 && !errors.Is(rerr, ErrNeedsLogin) &&
			sealed.liveWithin(token, a.now(), gracefulMinValidity) {
			slog.Warn("auth: oauth proactive refresh failed; serving still-valid access token",
				"login", login, "error", failText(err))
			return token, nil
		}
		return Token{}, fmt.Errorf("auth: %s: oauth refresh: %w", login, rerr)
	}
	next := a.sealedFrom(reply, sealed.Refresh)
	// The rotated refresh token must be sealed before use, even for a caller that left: the old one may be spent.
	if err := a.sealOAuth(context.WithoutCancel(ctx), profile, next); err != nil {
		return Token{}, err
	}
	tok := oauthToken(provider, profile, next)
	tok.Source = SourceMint // a live refresh grant ran; settle logs it, unlike a sealed-token vault hit
	tok.stampExpiry(a.now(), tok.ExpiresAt)
	return tok, nil
}

// refreshError marks a refused refresh grant as needing a new sign-in; transport failures stay as they are.
func refreshError(err error) error {
	var refused *TokenEndpointError
	if errors.As(err, &refused) && refused.Status/100 == http.StatusBadRequest/100 {
		return fmt.Errorf("%w: %w", err, ErrNeedsLogin)
	}
	return err
}

func oauthToken(provider registry.ProviderSpec, profile registry.ProfileSpec, sealed SealedOAuth) Token {
	token := newToken(provider, profile, IdentityUser)
	token.Value, token.Source = sealed.Access, SourceVault
	if sealed.Exp != 0 {
		token.ExpiresAt = time.Unix(sealed.Exp, 0)
	}
	return token
}

// sealedFrom keeps the previous refresh token when the endpoint does not rotate it.
func (a *Acquirer) sealedFrom(reply tokenReply, previousRefresh string) SealedOAuth {
	return SealedOAuth{
		Refresh: firstNonEmpty(reply.RefreshToken, previousRefresh), Access: reply.AccessToken,
		Sealed: a.now().UnixNano(), Exp: a.expiry(reply).Unix(),
	}
}

func oauthSecretName(profile registry.ProfileSpec) string {
	var u2mRef string
	if profile.AuthSpec.U2M != nil && !profile.AuthSpec.U2M.Disabled {
		u2mRef = cleanSecretRef(profile.AuthSpec.U2M.SecretRef)
	}
	return firstNonEmpty(
		u2mRef,
		cleanSecretRef(profile.AuthSpec.SecretRef),
		cleanSecretRef(profile.SecretName),
		registry.SecretName(profile.Provider, profile.ID, "OAUTH"),
	)
}

// readOAuth reads the sealed login; write asks for the read-write open a refresh keeps until it has sealed.
func (a *Acquirer) readOAuth(ctx context.Context, profile registry.ProfileSpec, write bool) (SealedOAuth, error) {
	store, err := a.vault.get(ctx, write)
	if err != nil {
		return SealedOAuth{}, fmt.Errorf("auth: %s: %w", profile.Login(), err)
	}
	if store == nil {
		return SealedOAuth{}, fmt.Errorf("auth: %s: oauth needs the vault: %w", profile.Login(), ErrNeedsLogin)
	}
	raw, err := store.GetSecret(ctx, oauthSecretName(profile))
	if errors.Is(err, vault.ErrNotFound) {
		return SealedOAuth{}, fmt.Errorf("auth: %s: %w: %w", profile.Login(), ErrNoCredential, ErrNeedsLogin)
	}
	if err != nil {
		return SealedOAuth{}, fmt.Errorf("auth: %s: read oauth secret: %w", profile.Login(), err)
	}
	var sealed SealedOAuth
	if err := json.Unmarshal([]byte(raw), &sealed); err != nil {
		return SealedOAuth{}, fmt.Errorf("auth: %s: oauth secret is not sealed JSON: %w", profile.Login(), ErrNeedsLogin)
	}
	return sealed, nil
}

func (a *Acquirer) sealOAuth(ctx context.Context, profile registry.ProfileSpec, sealed SealedOAuth) error {
	store, err := a.vault.get(ctx, true)
	if err != nil {
		return fmt.Errorf("auth: %s: seal oauth secret: %w", profile.Login(), err)
	}
	if store == nil {
		return fmt.Errorf("auth: %s: oauth needs the vault to store its refresh token", profile.Login())
	}
	raw, err := json.Marshal(sealed)
	if err != nil {
		return fmt.Errorf("auth: %s: encode oauth secret", profile.Login())
	}
	if err := store.SetSecret(ctx, oauthSecretName(profile), string(raw)); err != nil {
		return fmt.Errorf("auth: %s: seal oauth secret: %w", profile.Login(), err)
	}
	return nil
}

// oauthConfig reads typed U2M settings ahead of options; Databricks rows default to workspace OIDC endpoints.
func oauthConfig(provider registry.ProviderSpec, profile registry.ProfileSpec) (OAuthConfig, error) {
	option := func(key string) string { return optionString(key, profile.Options, provider.Options) }
	cfg := OAuthConfig{
		AuthURL:     option("auth_url"),
		TokenURL:    option("token_url"),
		ClientID:    option("client_id"),
		Scopes:      strings.Fields(option("scopes")),
		GroupID:     option("group_id"),
		RedirectURL: option("redirect_url"),
	}
	if port := option("redirect_port"); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil {
			return OAuthConfig{}, fmt.Errorf("oauth option redirect_port %q is not a number", port)
		}
		cfg.RedirectPort = n
		cfg.ExplicitPort = n > 0
	}
	u2m := profile.AuthSpec.U2M
	if u2m == nil {
		u2m = provider.AuthSpec.U2M
	} else if provider.AuthSpec.U2M != nil {
		merged := provider.AuthSpec.U2M.Merge(*u2m)
		u2m = &merged
	}
	cfg = applyTypedU2M(cfg, u2m)
	if host := workspaceHost(profile); profile.Provider.IsDatabricksWorkspace() && host != "" {
		cfg = databricksOAuthDefaults(cfg, host)
	}
	if cfg.AuthURL == "" || cfg.TokenURL == "" || cfg.ClientID == "" {
		return OAuthConfig{}, errors.New("oauth needs options auth_url, token_url and client_id")
	}
	return cfg, nil
}

func applyTypedU2M(cfg OAuthConfig, u2m *route.U2MCredentialSpec) OAuthConfig {
	if u2m == nil || u2m.Disabled {
		return cfg
	}
	if id := strings.TrimSpace(u2m.ClientID); id != "" {
		cfg.ClientID = id
	}
	if u2m.RedirectPort > 0 {
		cfg.RedirectPort = u2m.RedirectPort
		if u2m.RedirectPort != DatabricksCLIPort {
			cfg.ExplicitPort = true
		}
	}
	if len(u2m.Scopes) > 0 {
		cfg.Scopes = slices.Clone(u2m.Scopes)
	}
	if gid := strings.TrimSpace(u2m.GroupID); gid != "" {
		cfg.GroupID = gid
	}
	return cfg
}

func databricksOAuthDefaults(cfg OAuthConfig, host string) OAuthConfig {
	cfg.Host = firstNonEmpty(cfg.Host, host)
	cfg.AuthURL = firstNonEmpty(cfg.AuthURL, host+"/oidc/v1/authorize")
	cfg.TokenURL = firstNonEmpty(cfg.TokenURL, host+tokenPath)
	if len(cfg.Scopes) == 0 {
		cfg.Scopes = []string{"all-apis", "offline_access"}
	}
	if cfg.ClientID == "" {
		cfg.ClientID = databricksCLIClient
	}
	if cfg.ClientID == databricksCLIClient && cfg.RedirectPort == 0 && cfg.RedirectURL == "" {
		cfg.RedirectPort, cfg.RedirectURL = DatabricksCLIPort, databricksRedirectURL(DatabricksCLIPort)
	}
	return cfg
}

// authorize listens on loopback, hands the authorization URL to open, and exchanges the returned code.
func (a *Acquirer) authorize(
	ctx context.Context, cfg OAuthConfig, open func(string) error, paste io.Reader,
) (tokenReply, error) {
	pkce, err := GeneratePKCE()
	if err != nil {
		return tokenReply{}, err
	}
	state, err := randomText(16)
	if err != nil {
		return tokenReply{}, fmt.Errorf("generate oauth state: %w", err)
	}
	listener, redirect, err := listenCallback(ctx, cfg)
	if err != nil {
		return tokenReply{}, err
	}
	codes := serveCallback(listener, state, cfg.Host)
	defer codes.stop()
	if paste != nil {
		go codes.readPasted(paste, state, cfg.Host)
	}
	if err := open(buildAuthorizeURL(cfg, redirect, state, pkce)); err != nil {
		return tokenReply{}, fmt.Errorf("open authorization url: %w", err)
	}
	var result callbackResult
	select {
	case result = <-codes.results:
	case <-ctx.Done():
		return tokenReply{}, ctx.Err()
	}
	if result.err != nil {
		return tokenReply{}, result.err
	}
	form := url.Values{
		"grant_type": {"authorization_code"}, "code": {result.code}, "redirect_uri": {redirect},
		"client_id": {cfg.ClientID}, "code_verifier": {pkce.Verifier},
	}
	if cfg.GroupID != "" {
		form.Set("assume_group", cfg.GroupID)
	}
	return a.postToken(ctx, cfg.TokenURL, form, "", "")
}

func buildAuthorizeURL(cfg OAuthConfig, redirect, state string, pkce PKCE) string {
	query := url.Values{
		"response_type": {"code"}, "client_id": {cfg.ClientID}, "redirect_uri": {redirect}, "state": {state},
		"code_challenge": {pkce.Challenge}, "code_challenge_method": {pkce.Method},
		"scope": {strings.Join(cfg.Scopes, " ")},
	}
	if cfg.GroupID != "" {
		query.Set("assume_group", cfg.GroupID)
	}
	return cfg.AuthURL + "?" + query.Encode()
}

type callbackResult struct {
	code string
	err  error
}

// callbackServer is the one-shot loopback listener of a PKCE login.
type callbackServer struct {
	server  *http.Server
	results chan callbackResult
}

// serveCallback answers the first request carrying the expected state; other requests get a 400 and are ignored.
func serveCallback(listener net.Listener, state, expectedHost string) *callbackServer {
	results := make(chan callbackResult, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		result, ok := resultFromQuery(r.URL.Query(), state, expectedHost)
		if !ok {
			http.Error(w, "unexpected state", http.StatusBadRequest)
			return
		}
		select {
		case results <- result:
			if result.err != nil {
				http.Error(w, "sign-in failed", http.StatusBadRequest)
				return
			}
			fmt.Fprintln(w, "Sign-in received. You can close this tab.")
		default:
			http.Error(w, "sign-in already received", http.StatusConflict)
		}
	})
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = server.Serve(listener) }()
	return &callbackServer{server: server, results: results}
}

// resultFromQuery turns a redirect query into a result; ok is false when its state is not the login's.
func resultFromQuery(query url.Values, state, expectedHost string) (callbackResult, bool) {
	if subtle.ConstantTimeCompare([]byte(query.Get("state")), []byte(state)) != 1 {
		return callbackResult{}, false
	}
	if iss := strings.TrimSpace(query.Get("iss")); iss != "" && expectedHost != "" {
		if gotHost := normalizeHost(iss); gotHost == "" || !strings.EqualFold(gotHost, normalizeHost(expectedHost)) {
			return callbackResult{err: errors.New("authorization callback issuer does not match workspace host")}, true
		}
	}
	result := callbackResult{code: query.Get("code")}
	if result.code == "" {
		code := firstNonEmpty(oauthErrorCode(query.Get("error")), "no code returned")
		result.err = fmt.Errorf("authorization refused: %s", code)
	}
	return result, true
}

// readPasted reads one pasted redirect URL or bare code; a bare code has no state to check, a URL must match it.
func (s *callbackServer) readPasted(r io.Reader, state, expectedHost string) {
	line, err := bufio.NewReader(r).ReadString('\n')
	line = strings.TrimSpace(line)
	if line == "" {
		return // closed or empty stdin leaves the listener as the only path
	}
	_ = err
	result := callbackResult{code: line}
	if strings.ContainsAny(line, "?&=") {
		query := url.Values{}
		if parsed, perr := url.Parse(line); perr == nil && parsed.RawQuery != "" {
			query = parsed.Query()
		}
		var ok bool
		if result, ok = resultFromQuery(query, state, expectedHost); !ok {
			result = callbackResult{err: errors.New("pasted url has an unexpected or missing state")}
		}
	}
	select {
	case s.results <- result:
	default:
	}
}

// stop closes the listener; the Serve goroutine then returns http.ErrServerClosed.
func (s *callbackServer) stop() {
	ctx, cancel := context.WithTimeout(context.Background(), callbackGrace)
	defer cancel()
	if err := s.server.Shutdown(ctx); err != nil {
		_ = s.server.Close()
	}
}

// randomText returns n crypto/rand bytes as unpadded base64url.
func randomText(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
