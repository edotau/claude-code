package reach

import (
	"time"

	"github.com/edotau/claude-code/internal/core/route"
)

// RouteState is one model-wide or agent-specific observation; zero Healthy is not proof of a dead credential.
type RouteState struct {
	Healthy       bool      `json:"healthy"`
	Reason        string    `json:"reason,omitempty"`
	StatusCode    int       `json:"status_code,omitempty"`
	CooldownUntil time.Time `json:"cooldown_until,omitzero"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// LoginState carries metadata only; model holds apply to every agent while route observations remain agent-specific.
type LoginState struct {
	Login     route.LoginID                `json:"login"`
	Provider  route.ProviderID             `json:"provider"`
	Profile   route.ProfileID              `json:"profile"`
	HostURL   string                       `json:"host_url,omitempty"`
	Auth      AuthKind                     `json:"auth"`
	Health    LoginHealth                  `json:"health"`
	Identity  string                       `json:"identity,omitempty"`
	Source    string                       `json:"source,omitempty"`
	ExpiresAt time.Time                    `json:"expires_at,omitzero"`
	Models    map[route.ModelID]RouteState `json:"models,omitempty"`
	Routes    map[route.RouteID]RouteState `json:"routes,omitempty"`
	UpdatedAt time.Time                    `json:"updated_at"`
}

// CondemnHold is how long a needs_login, expired or error observation keeps a login out.
const CondemnHold = 10 * time.Minute

// Condemns reports whether the stored health still holds the login out; a stale mark or renewed token retries.
func (s LoginState) Condemns(now time.Time) bool {
	switch s.Health {
	case HealthNeedsLogin, HealthExpired, HealthError:
	default:
		return false
	}
	if now.Sub(s.UpdatedAt) >= CondemnHold {
		return false
	}
	// An expired mark beside an expiry still ahead means the token was replaced after the mark.
	return s.Health != HealthExpired || !now.Before(s.ExpiresAt)
}
