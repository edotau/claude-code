package databricks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
)

// ConflictingUnifiedAuthEnv lists Databricks Unified Auth variables scrubbed when injecting host and bearer token.
var ConflictingUnifiedAuthEnv = []string{
	"DATABRICKS_CONFIG_PROFILE",
	"DATABRICKS_CLIENT_ID",
	"DATABRICKS_CLIENT_SECRET",
	"DATABRICKS_AUTH_TYPE",
	"DATABRICKS_CONFIG_FILE",
}

// EnvResolution holds in-memory Databricks CLI environment variables and conflicting keys to unset.
type EnvResolution struct {
	Profile   route.ProfileID   `json:"profile"`
	Host      string            `json:"host"`
	Auth      reach.AuthKind    `json:"auth"`
	ExpiresAt time.Time         `json:"expires_at,omitzero"`
	Env       map[string]string `json:"env"`
	Unset     []string          `json:"unset"`
}

type externalCredential struct {
	TokenType   string `json:"token_type"`
	AccessToken string `json:"access_token"`
	Expiry      string `json:"expiry,omitempty"`
}

// ResolveEnv mints or reads a workspace Bearer token in memory without writing shadow config files.
func ResolveEnv(
	ctx context.Context, reg *registry.Registry, acq *auth.Acquirer, profile string, kind reach.AuthKind,
) (EnvResolution, error) {
	if kind != "" && !kind.Valid() {
		return EnvResolution{}, fmt.Errorf("databricks: unknown auth kind %q", kind)
	}
	if acq == nil {
		acq = auth.NewAcquirer(nil, nil)
	}
	prov, candidates, err := candidateEnvProfiles(reg, strings.TrimSpace(profile))
	if err != nil {
		return EnvResolution{}, err
	}
	var bestErr error
	for _, prof := range candidates {
		host := WorkspaceHost(prof, auth.DBXSection{})
		if host == "" {
			bestErr = preferAuthError(bestErr, fmt.Errorf("databricks: %s: workspace host is not configured", prof.Login()))
			continue
		}
		tok, usedKind, err := acquireWorkspaceToken(ctx, acq, prov, prof, kind)
		if err != nil {
			bestErr = preferAuthError(bestErr, err)
			continue
		}
		return EnvResolution{
			Profile:   prof.ID,
			Host:      host,
			Auth:      usedKind,
			ExpiresAt: tok.ExpiresAt,
			Env: map[string]string{
				"DATABRICKS_HOST":                  host,
				"DATABRICKS_TOKEN":                 tok.Value,
				"DATABRICKS_CLI_DISABLE_TELEMETRY": "1",
			},
			Unset: slices.Clone(ConflictingUnifiedAuthEnv),
		}, nil
	}
	return EnvResolution{}, bestErr
}

// CredentialJSON resolves rawHostOrProfile by normalized workspace host or ProfileID and encodes a Bearer JSON token.
func CredentialJSON(
	ctx context.Context, reg *registry.Registry, acq *auth.Acquirer, rawHostOrProfile string, kind reach.AuthKind,
) ([]byte, error) {
	matched, err := matchHostOrProfile(reg, rawHostOrProfile)
	if err != nil {
		return nil, err
	}
	res, err := ResolveEnv(ctx, reg, acq, matched, kind)
	if err != nil {
		return nil, err
	}
	cred := externalCredential{
		TokenType:   auth.KindBearer,
		AccessToken: res.Env["DATABRICKS_TOKEN"],
	}
	if !res.ExpiresAt.IsZero() {
		cred.Expiry = res.ExpiresAt.UTC().Format(time.RFC3339)
	}
	data, err := json.Marshal(cred)
	if err != nil {
		return nil, fmt.Errorf("databricks: encode credential json: %w", err)
	}
	return append(data, '\n'), nil
}

func matchHostOrProfile(reg *registry.Registry, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if wantHost := NormalizeWorkspaceHost(trimmed); wantHost != "" {
		profiles, err := ResolveProfiles(reg)
		if err != nil {
			return "", err
		}
		for _, p := range profiles {
			if WorkspaceHost(p, auth.DBXSection{}) == wantHost {
				return string(p.ID), nil
			}
		}
	}
	return trimmed, nil
}

func resolveEnvProfile(reg *registry.Registry, profile string) (registry.ProviderSpec, registry.ProfileSpec, error) {
	prov, candidates, err := candidateEnvProfiles(reg, profile)
	if err != nil {
		return registry.ProviderSpec{}, registry.ProfileSpec{}, err
	}
	return prov, candidates[0], nil
}

func candidateEnvProfiles(reg *registry.Registry, profile string) (registry.ProviderSpec, []registry.ProfileSpec, error) {
	if profile != "" {
		prov, prof, err := ResolveProfile(reg, route.ProfileID(profile))
		if err != nil {
			return registry.ProviderSpec{}, nil, err
		}
		return prov, []registry.ProfileSpec{prof}, nil
	}
	prov := databricksProvider(reg)
	profiles, err := ResolveProfiles(reg)
	if err != nil {
		return registry.ProviderSpec{}, nil, err
	}
	if len(profiles) == 0 {
		return registry.ProviderSpec{}, nil, missingProfileError(nil)
	}
	var enabled []registry.ProfileSpec
	for _, p := range profiles {
		if !p.Disabled {
			enabled = append(enabled, p)
		}
	}
	if len(enabled) == 0 {
		enabled = profiles
	}
	return prov, orderWorkspaceProfiles(enabled), nil
}

func orderWorkspaceProfiles(profiles []registry.ProfileSpec) []registry.ProfileSpec {
	out := slices.Clone(profiles)
	rank := func(id route.ProfileID) int {
		switch strings.ToLower(string(id)) {
		case "dev":
			return 0
		case "qa":
			return 1
		case "prod":
			return 2
		default:
			return 3
		}
	}
	slices.SortStableFunc(out, func(a, b registry.ProfileSpec) int {
		if ra, rb := rank(a.ID), rank(b.ID); ra != rb {
			return ra - rb
		}
		return strings.Compare(string(a.ID), string(b.ID))
	})
	return out
}

func acquireWorkspaceToken(
	ctx context.Context,
	acq *auth.Acquirer,
	prov registry.ProviderSpec,
	prof registry.ProfileSpec,
	kind reach.AuthKind,
) (auth.Token, reach.AuthKind, error) {
	if kind != "" {
		tok, err := acq.AcquireForAuth(ctx, prov, prof, kind)
		if err != nil {
			return auth.Token{}, "", err
		}
		if tok.Value == "" {
			return auth.Token{}, "", fmt.Errorf("databricks: %s: %w", prof.Login(), auth.ErrNoCredential)
		}
		return tok, kind, nil
	}
	var bestErr error
	for _, principal := range workspacePrincipals(prov, prof) {
		tok, err := acq.AcquireExact(ctx, prov, principal)
		if err == nil && tok.Value != "" {
			return tok, principal.Auth, nil
		}
		if err == nil {
			err = fmt.Errorf("databricks: %s: %w", principal.Login(), auth.ErrNoCredential)
		}
		bestErr = preferAuthError(bestErr, err)
	}
	if bestErr != nil {
		return auth.Token{}, "", bestErr
	}
	return auth.Token{}, "", fmt.Errorf("databricks: %s: %w", prof.Login(), auth.ErrNoCredential)
}

func workspacePrincipals(prov registry.ProviderSpec, prof registry.ProfileSpec) []registry.ProfileSpec {
	principals := prof.Principals(prov)
	if len(principals) == 1 && prof.AuthSpec.M2M == nil && prof.AuthSpec.U2M == nil && prof.AuthSpec.PAT == nil {
		if principals[0].Auth == reach.AuthOAuth {
			m2m := principals[0].Clone()
			m2m.Auth = reach.AuthM2M
			pat := principals[0].Clone()
			pat.Auth = reach.AuthPAT
			return []registry.ProfileSpec{m2m, principals[0], pat}
		}
	}
	return principals
}

func preferAuthError(cur, next error) error {
	if next == nil {
		return cur
	}
	if cur == nil {
		return next
	}
	curMissing, nextMissing := errors.Is(cur, auth.ErrNoCredential), errors.Is(next, auth.ErrNoCredential)
	if curMissing && !nextMissing {
		return next
	}
	if !curMissing && nextMissing {
		return cur
	}
	if !errors.Is(cur, auth.ErrNeedsLogin) && errors.Is(next, auth.ErrNeedsLogin) {
		return next
	}
	return cur
}
