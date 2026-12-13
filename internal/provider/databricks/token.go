package databricks

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
)

// TokenReport describes an acquired token without its value.
type TokenReport struct {
	Profile     route.ProfileID `json:"profile"`
	Host        string          `json:"host,omitempty"`
	Auth        reach.AuthKind  `json:"auth"`
	ExpiresAt   time.Time       `json:"expires_at,omitzero"`
	Fingerprint string          `json:"fingerprint"`
	Length      int             `json:"length"`
}

// FetchToken acquires a workspace token (m2m first, else oauth, or pinned authKind); TokenReport omits raw bytes.
func FetchToken(
	ctx context.Context, reg *registry.Registry, acq *auth.Acquirer, profile string, authKind reach.AuthKind,
) (TokenReport, string, error) {
	if authKind != "" && !authKind.Valid() {
		return TokenReport{}, "", fmt.Errorf("databricks: unknown auth kind %q", authKind)
	}
	if acq == nil {
		acq = auth.NewAcquirer(nil, nil)
	}
	prov, candidates, err := candidateEnvProfiles(reg, strings.TrimSpace(profile))
	if err != nil {
		return TokenReport{}, "", err
	}
	var bestErr error
	for _, prof := range candidates {
		if err := forgetCachedM2M(ctx, acq, prov, prof, authKind); err != nil {
			bestErr = preferAuthError(bestErr, err)
			continue
		}
		tok, usedKind, err := acquireWorkspaceToken(ctx, acq, prov, prof, authKind)
		if err != nil {
			bestErr = preferAuthError(bestErr, err)
			continue
		}
		rep := TokenReport{
			Profile:     prof.ID,
			Host:        WorkspaceHost(prof, auth.DBXSection{}),
			Auth:        usedKind,
			ExpiresAt:   tok.ExpiresAt,
			Fingerprint: auth.Fingerprint(tok.Value),
			Length:      len(tok.Value),
		}
		return rep, tok.Value, nil
	}
	return TokenReport{}, "", bestErr
}

func forgetCachedM2M(
	ctx context.Context, acq *auth.Acquirer, prov registry.ProviderSpec, prof registry.ProfileSpec, authKind reach.AuthKind,
) error {
	if authKind != reach.AuthM2M && (authKind != "" || prof.Auth != reach.AuthM2M) {
		return nil
	}
	providerID := cmp.Or(prof.Provider, prov.ID, route.ProviderDatabricks)
	slot := auth.Slot{
		Auth:       reach.AuthM2M,
		SecretName: registry.SecretName(providerID, prof.ID, suffixAccess),
	}
	return acq.Cache().Forget(ctx, providerID.Login(prof.ID), slot)
}
