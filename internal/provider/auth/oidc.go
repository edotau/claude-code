package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/provider/registry"
)

const (
	// DatabricksCLIPortMax is the last loopback fallback port registered for databricks-cli.
	DatabricksCLIPortMax = 8040

	oidcWellKnownPath    = "/oidc/.well-known/oauth-authorization-server"
	oidcDiscoveryTimeout = 5 * time.Second
)

// ErrOAuthNotSupported indicates the workspace returned HTTP 404 for OIDC authorization server discovery.
var ErrOAuthNotSupported = errors.New("workspace does not support OAuth")

type oidcMetadata struct {
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
}

// RedirectPortFromAuthURL extracts the loopback port from authURL's redirect_uri parameter, or 0 if absent.
func RedirectPortFromAuthURL(authURL string) int {
	parsed, err := url.Parse(strings.TrimSpace(authURL))
	if err != nil {
		return 0
	}
	redirect := strings.TrimSpace(parsed.Query().Get("redirect_uri"))
	if redirect == "" {
		return 0
	}
	ru, err := url.Parse(redirect)
	if err != nil {
		return 0
	}
	port, err := strconv.Atoi(ru.Port())
	if err != nil || port <= 0 || port > 65535 {
		return 0
	}
	return port
}

func hasCustomOAuthEndpoints(provider registry.ProviderSpec, profile registry.ProfileSpec) bool {
	return optionString("auth_url", profile.Options, provider.Options) != "" ||
		optionString("token_url", profile.Options, provider.Options) != ""
}

func (a *Acquirer) resolveLoginOAuthConfig(
	ctx context.Context, provider registry.ProviderSpec, profile registry.ProfileSpec,
) (OAuthConfig, error) {
	cfg, err := oauthConfig(provider, profile)
	if err != nil {
		return OAuthConfig{}, err
	}
	if !profile.Provider.IsDatabricksWorkspace() || cfg.Host == "" || hasCustomOAuthEndpoints(provider, profile) {
		return cfg, nil
	}
	authURL, tokenURL, err := a.discoverOIDCEndpoints(ctx, cfg.Host)
	if err != nil {
		return OAuthConfig{}, err
	}
	if authURL != "" && tokenURL != "" {
		cfg.AuthURL, cfg.TokenURL = authURL, tokenURL
	}
	return cfg, nil
}

func (a *Acquirer) discoverOIDCEndpoints(ctx context.Context, host string) (authURL, tokenURL string, err error) {
	dctx, cancel := context.WithTimeout(ctx, oidcDiscoveryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(dctx, http.MethodGet, host+oidcWellKnownPath, nil)
	if err != nil {
		return "", "", nil
	}
	req.Header.Set("Accept", "application/json")
	resp, err := a.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		return "", "", nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return "", "", ErrOAuthNotSupported
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenBody))
	if err != nil {
		return "", "", nil
	}
	var meta oidcMetadata
	if err := json.Unmarshal(body, &meta); err != nil {
		return "", "", nil
	}
	aURL, aOK := validOIDCEndpoint(meta.AuthorizationEndpoint, host)
	tURL, tOK := validOIDCEndpoint(meta.TokenEndpoint, host)
	if !aOK || !tOK {
		return "", "", nil
	}
	return aURL, tURL, nil
}

func validOIDCEndpoint(raw, host string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" || u.User != nil {
		return "", false
	}
	if strings.EqualFold(u.Scheme, "https") {
		return trimmed, true
	}
	if strings.EqualFold(u.Scheme, "http") && strings.EqualFold(normalizeHost(trimmed), normalizeHost(host)) {
		return trimmed, true
	}
	return "", false
}

func (a *Acquirer) postRefreshToken(
	ctx context.Context, provider registry.ProviderSpec, profile registry.ProfileSpec,
	cfg OAuthConfig, refreshToken string,
) (tokenReply, error) {
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
		"client_id":     {cfg.ClientID},
	}
	if cfg.GroupID != "" {
		form.Set("assume_group", cfg.GroupID)
	}
	reply, err := a.postToken(ctx, cfg.TokenURL, form, "", "")
	if err == nil {
		return reply, nil
	}
	var te *TokenEndpointError
	if errors.As(err, &te) && te.Status == http.StatusNotFound &&
		profile.Provider.IsDatabricksWorkspace() && cfg.Host != "" && !hasCustomOAuthEndpoints(provider, profile) {
		_, tokURL, derr := a.discoverOIDCEndpoints(ctx, cfg.Host)
		if errors.Is(derr, ErrOAuthNotSupported) {
			return tokenReply{}, fmt.Errorf("%w: %w", ErrOAuthNotSupported, ErrNeedsLogin)
		}
		if derr == nil && tokURL != "" && tokURL != cfg.TokenURL {
			return a.postToken(ctx, tokURL, form, "", "")
		}
	}
	return tokenReply{}, err
}

func listenCallback(ctx context.Context, cfg OAuthConfig) (net.Listener, string, error) {
	lc := &net.ListenConfig{}
	if canScanDatabricksPorts(cfg) {
		var lastErr error
		for port := DatabricksCLIPort; port <= DatabricksCLIPortMax; port++ {
			ln, err := lc.Listen(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
			if err == nil {
				return ln, databricksRedirectURL(ln.Addr().(*net.TCPAddr).Port), nil
			}
			if ctx.Err() != nil {
				return nil, "", fmt.Errorf("listen for oauth callback: %w", ctx.Err())
			}
			lastErr = err
		}
		return nil, "", fmt.Errorf("listen for oauth callback on ports %d-%d: %w",
			DatabricksCLIPort, DatabricksCLIPortMax, lastErr)
	}
	ln, err := lc.Listen(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.RedirectPort)))
	if err != nil {
		return nil, "", fmt.Errorf("listen for oauth callback: %w", err)
	}
	return ln, resolveBoundRedirectURL(cfg, ln.Addr().(*net.TCPAddr).Port), nil
}

func canScanDatabricksPorts(cfg OAuthConfig) bool {
	return cfg.ClientID == databricksCLIClient && !cfg.ExplicitPort &&
		(cfg.RedirectPort == 0 || cfg.RedirectPort == DatabricksCLIPort) &&
		(cfg.RedirectURL == "" || cfg.RedirectURL == databricksRedirectURL(DatabricksCLIPort))
}

func resolveBoundRedirectURL(cfg OAuthConfig, boundPort int) string {
	if cfg.RedirectURL != "" {
		return cfg.RedirectURL
	}
	if cfg.ClientID == databricksCLIClient {
		return databricksRedirectURL(boundPort)
	}
	return fmt.Sprintf("http://127.0.0.1:%d/callback", boundPort)
}

func databricksRedirectURL(port int) string {
	return "http://localhost:" + strconv.Itoa(port)
}
