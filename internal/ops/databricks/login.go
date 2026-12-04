package databricks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/tools/browser"
)

// LoginSchemaVersion is the JSON schema version of LoginResult.
const LoginSchemaVersion = 1

// LoginOpts configures a Databricks profile sign-in or SP credential verification run.
type LoginOpts struct {
	Profile   string
	User      bool
	NoBrowser bool
	Port      int
	// Paste, when set, is read for the redirected URL or code beside the callback listener.
	Paste   io.Reader
	OpenURL func(authURL string) error
}

// LoginResult reports the outcome of a Databricks login without exposing any secret values.
type LoginResult struct {
	Schema      int             `json:"schema"`
	Profile     route.ProfileID `json:"profile"`
	Login       route.LoginID   `json:"login"`
	Host        string          `json:"host"`
	Auth        reach.AuthKind  `json:"auth"`
	Identity    string          `json:"identity"`
	Source      string          `json:"source"`
	ExpiresAt   time.Time       `json:"expires_at,omitzero"`
	Fingerprint string          `json:"fingerprint,omitempty"`
	AuthURL     string          `json:"auth_url,omitempty"`
}

// Login runs the PKCE OAuth flow or SP credential verification for a Databricks profile and persists the token.
func Login(
	ctx context.Context,
	reg *registry.Registry,
	acq *auth.Acquirer,
	opts LoginOpts,
) (LoginResult, error) {
	if acq == nil {
		return LoginResult{}, errors.New("databricks: login requires a non-nil auth acquirer")
	}
	prov, prof, err := ResolveProfile(reg, route.ProfileID(strings.TrimSpace(opts.Profile)))
	if err != nil {
		return LoginResult{}, err
	}
	host := WorkspaceHost(prof, auth.DBXSection{})
	if host == "" {
		return LoginResult{}, fmt.Errorf("databricks: %s: workspace host is not configured", prof.Login())
	}
	prof.WorkspaceHost = host
	if prof.BaseURL == "" {
		prof.BaseURL = host
	}
	if opts.User || prof.Auth == reach.AuthOAuth {
		return runOAuthLogin(ctx, prov, prof, acq, opts, host)
	}
	return runSPVerify(ctx, prov, prof, acq, host)
}

func runOAuthLogin(
	ctx context.Context,
	prov registry.ProviderSpec,
	prof registry.ProfileSpec,
	acq *auth.Acquirer,
	opts LoginOpts,
	host string,
) (LoginResult, error) {
	target := prof.Clone()
	target.Auth = reach.AuthOAuth
	if target.Options == nil {
		target.Options = make(map[string]any)
	}
	if opts.Port > 0 {
		portStr := strconv.Itoa(opts.Port)
		target.Options["redirect_port"] = portStr
		if _, hasURL := target.Options["redirect_url"]; !hasURL {
			target.Options["redirect_url"] = "http://localhost:" + portStr
		}
	}
	var capturedURL string
	openFn := func(authURL string) error {
		capturedURL = authURL
		if opts.OpenURL != nil {
			return opts.OpenURL(authURL)
		}
		if opts.NoBrowser {
			return nil
		}
		return browser.OpenURL(ctx, authURL, "")
	}
	tok, err := acq.LoginPaste(ctx, prov, target, openFn, opts.Paste)
	if err != nil {
		return LoginResult{}, err
	}
	if persistErr := acq.Cache().PersistErr(); persistErr != nil {
		return LoginResult{}, persistErr
	}
	return buildLoginResult(target, host, tok, capturedURL), nil
}

func runSPVerify(
	ctx context.Context,
	prov registry.ProviderSpec,
	prof registry.ProfileSpec,
	acq *auth.Acquirer,
	host string,
) (LoginResult, error) {
	target := prof.Clone()
	if target.Auth == "" {
		target.Auth = reach.AuthM2M
	}
	slot := auth.Slot{
		SecretName: registry.SecretName(target.Provider, target.ID, "M2M_ACCESS"),
	}
	if err := acq.Cache().Forget(ctx, target.Login(), slot); err != nil {
		return LoginResult{}, err
	}
	tok, err := acq.Acquire(ctx, prov, target)
	if err != nil {
		return LoginResult{}, err
	}
	if tok.Value == "" {
		return LoginResult{}, fmt.Errorf("databricks: %s: credential verification returned an empty token", target.Login())
	}
	if persistErr := acq.Cache().PersistErr(); persistErr != nil {
		return LoginResult{}, persistErr
	}
	return buildLoginResult(target, host, tok, ""), nil
}

func buildLoginResult(
	prof registry.ProfileSpec,
	host string,
	tok auth.Token,
	authURL string,
) LoginResult {
	return LoginResult{
		Schema:      LoginSchemaVersion,
		Profile:     prof.ID,
		Login:       prof.Login(),
		Host:        host,
		Auth:        prof.Auth,
		Identity:    tok.Identity,
		Source:      tok.Source,
		ExpiresAt:   tok.ExpiresAt,
		Fingerprint: auth.Fingerprint(tok.Value),
		AuthURL:     authURL,
	}
}

// FormatLoginJSON encodes a LoginResult as indented JSON with a trailing newline.
func FormatLoginJSON(res LoginResult) ([]byte, error) {
	if res.Schema == 0 {
		res.Schema = LoginSchemaVersion
	}
	data, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("databricks: marshal login result: %w", err)
	}
	return append(data, '\n'), nil
}
