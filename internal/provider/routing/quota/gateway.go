package quota

import (
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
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

// RecordGateway holds an AI Gateway login, or one of its models, after a refused answer. The hold is keyed by the
// ai-gateway login alone, so the serving login of the same workspace is never written; other providers are ignored.
func (t *Tracker) RecordGateway(login route.LoginID, model route.ModelID, a meter.GatewayAnswer, now time.Time) error {
	if t == nil || !a.Limits.Seen() || login.Provider() != route.ProviderAIGateway {
		return nil
	}
	if !a.Quota && !a.PerModel {
		model = "" // a plain 429 is the login's
	}
	wait := min(a.Limits.RetryAfter, gatewayStatedMax)
	if wait <= 0 {
		wait = gatewayRateHold
		if a.Quota {
			wait = gatewayQuotaHold
		}
	}
	return t.mutate(login, model, now, func(state *Snapshot) bool {
		applyHold(state, login, model, Hold{Until: now.Add(wait), Seen: now, Reason: reasonGateway})
		if state.Gateways == nil {
			state.Gateways = make(map[route.LoginID]Gateway)
		}
		state.Gateways[login] = Gateway{Limits: a.Limits, Model: model}
		return true
	})
}
