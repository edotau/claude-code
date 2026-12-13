package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/provider/registry"
)

const (
	tokenPath = "/oidc/v1/token"
	// maxTokenBody bounds a token endpoint reply; real replies are a few kilobytes.
	maxTokenBody = 1 << 20
)

// m2mInputs are the resolved client-credentials inputs of one profile; secret is never logged.
type m2mInputs struct {
	host, clientID, secret string
}

// bind hashes the inputs so a token minted for another host, client or secret is never served.
func (in m2mInputs) bind() string {
	sum := sha256.Sum256([]byte(in.host + "\x00" + in.clientID + "\x00" + in.secret))
	return hex.EncodeToString(sum[:])
}

// Error descriptions are deliberately not decoded because token endpoints may echo submitted credentials.
type tokenReply struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	Error        string `json:"error"`
}

// m2m mints a service-principal token once per (login, m2m) lane and serves it until expiry minus skew.
func (a *Acquirer) m2m(
	ctx context.Context, provider registry.ProviderSpec, profile registry.ProfileSpec,
) (Token, error) {
	in, err := a.m2mInputs(ctx, provider, profile)
	if err != nil {
		return Token{}, fmt.Errorf("auth: %s: %w", profile.Login(), err)
	}
	slot := Slot{
		Auth:       reach.AuthM2M,
		Bind:       in.bind(),
		SecretName: registry.SecretName(profile.Provider, profile.ID, "M2M_ACCESS"),
	}
	return a.cache.Do(ctx, profile.Login(), slot, func(ctx context.Context) (Token, error) {
		form := url.Values{"grant_type": {"client_credentials"}, "scope": {"all-apis"}}
		reply, err := a.postToken(ctx, in.host+tokenPath, form, in.clientID, in.secret)
		if err != nil {
			return Token{}, fmt.Errorf("auth: %s: m2m mint: %w", profile.Login(), err)
		}
		token := newToken(provider, profile, IdentitySP)
		token.Value, token.Source = reply.AccessToken, SourceMint
		token.stampExpiry(a.now(), a.expiry(reply))
		return token, nil
	})
}

// m2mInputs resolves host, client id and secret from typed AuthSpec.M2M and vault before touching ~/.databrickscfg.
func (a *Acquirer) m2mInputs(
	ctx context.Context, provider registry.ProviderSpec, profile registry.ProfileSpec,
) (m2mInputs, error) {
	eff := provider.EffectiveAuth(profile)
	m2mSpec := profile.AuthSpec.M2M
	if m2mSpec == nil {
		m2mSpec = provider.AuthSpec.M2M
	} else if provider.AuthSpec.M2M != nil {
		merged := provider.AuthSpec.M2M.Merge(*m2mSpec)
		m2mSpec = &merged
	}
	if m2mSpec != nil && m2mSpec.Disabled {
		return m2mInputs{}, fmt.Errorf("m2m disabled: %w", ErrNoCredential)
	}
	in := m2mInputs{host: workspaceHost(profile)}
	var specSecretRef, sourceSection string
	if m2mSpec != nil {
		in.clientID = strings.TrimSpace(m2mSpec.ClientID)
		specSecretRef = cleanSecretRef(m2mSpec.ClientSecretRef)
		sourceSection = strings.TrimSpace(m2mSpec.SourceSection)
	}
	if in.clientID == "" {
		id, _, err := a.vaultFirst(ctx, cleanSecretRef(eff.ClientIDRef), cleanSecretRef(profile.ClientIDSecret))
		if err != nil {
			return m2mInputs{}, err
		}
		in.clientID = firstNonEmpty(id, optionString("client_id", profile.Options))
	}
	secretNames := []string{
		specSecretRef,
		cleanSecretRef(eff.ClientSecretRef),
		cleanSecretRef(profile.ClientSecretName),
		registry.SecretName(profile.Provider, profile.ID, "M2M"),
	}
	var err error
	if in.secret, _, err = a.vaultFirst(ctx, secretNames...); err != nil {
		return m2mInputs{}, err
	}
	if in.complete() == nil {
		return in, nil
	}
	return a.m2mFromConfig(profile, sourceSection, in)
}

func (a *Acquirer) m2mFromConfig(
	profile registry.ProfileSpec, sourceSection string, in m2mInputs,
) (m2mInputs, error) {
	cfg, err := a.databricksConfig()
	if err != nil {
		return m2mInputs{}, err
	}
	name := firstNonEmpty(sourceSection, optionString("cli_profile", profile.Options), string(profile.ID))
	section, _ := cfg.Section(name)
	in.host = firstNonEmpty(in.host, normalizeHost(section.Host))
	if in.clientID == "" || section.ClientID == "" || section.ClientID == in.clientID {
		in.clientID = firstNonEmpty(in.clientID, section.ClientID)
		in.secret = firstNonEmpty(in.secret, section.ClientSecret)
	}
	return in, in.complete()
}

// complete names the first input no source supplied.
func (in m2mInputs) complete() error {
	missing := [][2]string{{"workspace host", in.host}, {"client id", in.clientID}, {"client secret", in.secret}}
	for _, field := range missing {
		if field[1] == "" {
			return fmt.Errorf("no %s in the registry, vault or databricks config: %w", field[0], ErrNoCredential)
		}
	}
	return nil
}

// databricksConfig reads the config file; a missing file is an empty config.
func (a *Acquirer) databricksConfig() (DBXConfig, error) {
	path, err := a.cfgPath()
	if err != nil {
		return DBXConfig{}, err
	}
	return LoadDatabricksConfig(path)
}

// postToken sends one form POST to a token endpoint; basic auth is used when clientSecret is non-empty.
func (a *Acquirer) postToken(
	ctx context.Context, endpoint string, form url.Values, clientID, clientSecret string,
) (tokenReply, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return tokenReply{}, errors.New("build token request: invalid endpoint")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if clientSecret != "" {
		req.SetBasicAuth(clientID, clientSecret)
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return tokenReply{}, fmt.Errorf("token endpoint: %w", httpx.SafeError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenBody))
	if err != nil {
		return tokenReply{}, fmt.Errorf("token endpoint: read reply: %w", httpx.SafeError(err))
	}
	var reply tokenReply
	// A non-JSON body is described by its status alone, so an echoed secret never reaches an error.
	decodeErr := json.Unmarshal(body, &reply)
	if resp.StatusCode != http.StatusOK || reply.Error != "" {
		return tokenReply{}, &TokenEndpointError{
			Host: req.URL.Host, Status: resp.StatusCode, Code: oauthErrorCode(reply.Error),
		}
	}
	if decodeErr != nil || reply.AccessToken == "" {
		return tokenReply{}, errors.New("token endpoint: reply holds no access_token")
	}
	return reply, nil
}

// TokenEndpointError is a refusal from an OAuth2 token endpoint; callers classify it by Status and Code.
type TokenEndpointError struct {
	Host   string
	Status int
	Code   string
}

func (e *TokenEndpointError) Error() string {
	text := fmt.Sprintf("token endpoint: HTTP %d", e.Status)
	if code := oauthErrorCode(e.Code); code != "" {
		text += " " + code
	}
	return text
}

func oauthErrorCode(code string) string {
	switch code {
	case "invalid_request", "invalid_client", "invalid_grant", "unauthorized_client",
		"unsupported_grant_type", "invalid_scope", "access_denied", "server_error", "temporarily_unavailable":
		return code
	}
	return ""
}

// expiry turns expires_in into a time; a reply without one is treated as short-lived, not eternal.
func (a *Acquirer) expiry(reply tokenReply) time.Time {
	if reply.ExpiresIn <= 0 {
		return a.now().Add(commandTTL)
	}
	return a.now().Add(time.Duration(reply.ExpiresIn) * time.Second)
}

// workspaceHost prefers the explicit workspace host, else the profile endpoint host or base URL.
func workspaceHost(profile registry.ProfileSpec) string {
	return firstNonEmpty(
		normalizeHost(profile.WorkspaceHost),
		normalizeHost(profile.Endpoint.Host),
		normalizeHost(profile.BaseURL),
		normalizeHost(profile.Endpoint.BaseURL),
	)
}

// normalizeHost returns "https://host[:port]" with no path; a bare host gains the https scheme.
func normalizeHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return ""
	}
	return strings.ToLower(parsed.Scheme) + "://" + strings.ToLower(parsed.Host)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
