package reach

import (
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
)

// AccountAuth carries non-secret auth metadata bound to one provider profile.
type AccountAuth struct {
	Kind      AuthKind    `json:"kind"`
	Health    LoginHealth `json:"health,omitempty"`
	Source    string      `json:"source,omitempty"`
	Identity  string      `json:"identity,omitempty"`
	ExpiresAt time.Time   `json:"expires_at,omitzero"`
	Error     string      `json:"error,omitempty"`
}

// AccountBinding couples provider, profile, host URL, and auth metadata into one atomic unit so profiles never mix.
type AccountBinding struct {
	Provider route.ProviderID `json:"provider"`
	Profile  route.ProfileID  `json:"profile"`
	HostURL  string           `json:"host_url"`
	Auth     AccountAuth      `json:"auth"`
}

// Valid reports whether provider and profile are populated.
func (b AccountBinding) Valid() bool {
	return b.Provider.Valid() && b.Profile.Valid()
}

// NormalizedHost returns HostURL trimmed, lowercased, and stripped of any trailing slash.
func (b AccountBinding) NormalizedHost() string {
	return strings.TrimRight(strings.ToLower(strings.TrimSpace(b.HostURL)), "/")
}

// Matches reports whether b belongs to the given provider, profile, and optional host URL.
func (b AccountBinding) Matches(provider route.ProviderID, profile route.ProfileID, hostURL string) bool {
	if b.Provider != provider || b.Profile != profile {
		return false
	}
	wantHost := strings.TrimRight(strings.ToLower(strings.TrimSpace(hostURL)), "/")
	gotHost := b.NormalizedHost()
	if wantHost != "" && gotHost != "" && wantHost != gotHost {
		return false
	}
	return true
}
