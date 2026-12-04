package databricks

import (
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

// FetchToken acquires a token for the profile; authKind overrides the profile's own kind when set.
// The value is returned only so the caller can copy it; the report never holds it.
func FetchToken(
	ctx context.Context, reg *registry.Registry, acq *auth.Acquirer, profile string, authKind reach.AuthKind,
) (TokenReport, string, error) {
	if authKind != "" && !authKind.Valid() {
		return TokenReport{}, "", fmt.Errorf("databricks: unknown auth kind %q", authKind)
	}
	prov, prof, err := ResolveProfile(reg, route.ProfileID(strings.TrimSpace(profile)))
	if err != nil {
		return TokenReport{}, "", err
	}
	target := prof.Clone()
	if authKind != "" {
		target.Auth = authKind
	}
	if target.Auth == reach.AuthM2M {
		slot := auth.Slot{SecretName: registry.SecretName(target.Provider, target.ID, suffixAccess)}
		if err := acq.Cache().Forget(ctx, target.Login(), slot); err != nil {
			return TokenReport{}, "", err
		}
	}
	tok, err := acq.Acquire(ctx, prov, target)
	if err != nil {
		return TokenReport{}, "", err
	}
	if tok.Value == "" {
		return TokenReport{}, "", fmt.Errorf("databricks: %s: %w", target.Login(), auth.ErrNoCredential)
	}
	rep := TokenReport{
		Profile: target.ID, Host: WorkspaceHost(target, auth.DBXSection{}), Auth: target.Auth,
		ExpiresAt: tok.ExpiresAt, Fingerprint: auth.Fingerprint(tok.Value), Length: len(tok.Value),
	}
	return rep, tok.Value, nil
}
