package quota

import (
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
)

const (
	reasonGateway    = "gateway"
	gatewayRateHold  = time.Minute      // a gateway 429 that states no Retry-After; the same default as Record429
	gatewayQuotaHold = 30 * time.Minute // a gateway quota refusal that states none; as RecordQuotaExhausted
	gatewayStatedMax = 24 * time.Hour   // no stated wait is believed past a day
)

// Gateway is one AI Gateway login's last refused reading; it keeps which gateway header names the answer carried.
type Gateway struct {
	Limits meter.GatewayLimits `json:"limits,omitzero"`
	Model  route.ModelID       `json:"model,omitempty"` // the held model; empty for a login-wide hold
}

// RecordGateway holds an AI Gateway login (or Databricks gateway surface) after a refused gateway answer.
func (t *Tracker) RecordGateway(login route.LoginID, model route.ModelID, a meter.GatewayAnswer, now time.Time) error {
	if login.Provider() == route.ProviderDatabricks {
		return t.RecordSurfaceGateway(login, "", route.SurfaceGateway, model, a, now)
	}
	return t.RecordSurfaceGateway(login, "", "", model, a, now)
}

// RecordSurfaceGateway holds an AI Gateway or Databricks gateway cell without blocking sibling principals or serving.
func (t *Tracker) RecordSurfaceGateway(
	login route.LoginID, auth reach.AuthKind, surface route.Surface, model route.ModelID, a meter.GatewayAnswer, now time.Time,
) error {
	if t == nil || !a.Limits.Seen() {
		return nil
	}
	provider := login.Provider()
	if provider != route.ProviderAIGateway && provider != route.ProviderDatabricks {
		return nil
	}
	if provider == route.ProviderDatabricks && surface == "" {
		surface = route.SurfaceGateway
	}
	if err := validateScope(auth, surface); err != nil {
		return err
	}
	if !a.Quota && !a.PerModel {
		model = "" // a plain 429 is the scope's
	}
	wait := gatewayWait(a)
	if provider == route.ProviderAIGateway && auth == "" && surface == "" {
		return t.mutate(login, model, now, func(state *Snapshot) bool {
			applyHold(state, login, model, Hold{Until: now.Add(wait), Seen: now, Reason: reasonGateway})
			if state.Gateways == nil {
				state.Gateways = make(map[route.LoginID]Gateway)
			}
			state.Gateways[login] = Gateway{Limits: a.Limits, Model: model}
			return true
		})
	}
	scope := SurfaceScopeKey(login, auth, surface)
	return t.mutate(login, model, now, func(state *Snapshot) bool {
		applySurfaceHold(state, scope, model, Hold{Until: now.Add(wait), Seen: now, Reason: reasonGateway})
		if state.SurfaceGateways == nil {
			state.SurfaceGateways = make(map[string]Gateway)
		}
		state.SurfaceGateways[scope] = Gateway{Limits: a.Limits, Model: model}
		return true
	})
}

func gatewayWait(a meter.GatewayAnswer) time.Duration {
	if wait := min(a.Limits.RetryAfter, gatewayStatedMax); wait > 0 {
		return wait
	}
	if a.Quota {
		return gatewayQuotaHold
	}
	return gatewayRateHold
}
