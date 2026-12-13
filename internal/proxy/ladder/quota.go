package ladder

import (
	"context"
	"net/http"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
)

// surfaceQuotaRecorder is optional on QuotaRecorder (*quota.Tracker has it) for (Login, Auth, Surface, Model) holds.
type surfaceQuotaRecorder interface {
	AvailableSurface(
		login route.LoginID, auth reach.AuthKind, surface route.Surface, model route.ModelID, now time.Time,
	) (bool, time.Time)
	RecordSurface429(
		login route.LoginID, auth reach.AuthKind, surface route.Surface, model route.ModelID, headers http.Header, now time.Time,
	) error
	RecordSurfaceQuotaExhausted(
		login route.LoginID, auth reach.AuthKind, surface route.Surface, model route.ModelID, reset, now time.Time,
	) error
	RecordSurfaceHeaders(
		login route.LoginID, auth reach.AuthKind, surface route.Surface, model route.ModelID, headers http.Header, now time.Time,
	) error
	RecordSurfaceFailure(
		login route.LoginID, auth reach.AuthKind, surface route.Surface, model route.ModelID, retryAfter time.Duration, now time.Time,
	) error
	RecordSurfaceAuthFailure(login route.LoginID, auth reach.AuthKind, now time.Time) error
	RecordSurfaceSuccess(
		login route.LoginID, auth reach.AuthKind, surface route.Surface, model route.ModelID, now time.Time,
	) error
	RecordSurfaceGateway(
		login route.LoginID, auth reach.AuthKind, surface route.Surface, model route.ModelID, a meter.GatewayAnswer, now time.Time,
	) error
}

// targetReminter is optional on Sender (*upstream.Caller satisfies it) so a 401 drops only the hop's auth lane.
type targetReminter interface {
	RemintTarget(ctx context.Context, t route.Resolved) bool
}

func (w *Walker) hopScope(t route.Resolved) (reach.AuthKind, route.Surface) {
	auth := reach.AuthKind(t.PrincipalAuth())
	var surf route.Surface
	if t.Provider.IsDatabricksWorkspace() {
		surf = w.targetSurface(t)
	}
	return auth, surf
}

func (w *Walker) hopKey(t route.Resolved) string {
	auth, surf := w.hopScope(t)
	return string(t.Login) + "|" + string(auth) + "|" + string(surf)
}

func (w *Walker) available(t route.Resolved, now time.Time) (bool, time.Time) {
	if sq, ok := w.cfg.Quota.(surfaceQuotaRecorder); ok {
		auth, surf := w.hopScope(t)
		return sq.AvailableSurface(t.Login, auth, surf, t.Model, now)
	}
	return w.cfg.Quota.Available(t.Login, t.Model, now)
}

func (w *Walker) remint(ctx context.Context, t route.Resolved) bool {
	if tr, ok := w.cfg.Sender.(targetReminter); ok {
		return tr.RemintTarget(ctx, t)
	}
	return w.cfg.Sender.Remint(ctx, t.Login)
}

func (w *Walker) recordSuccess(t route.Resolved, now time.Time) error {
	if sq, ok := w.cfg.Quota.(surfaceQuotaRecorder); ok {
		auth, surf := w.hopScope(t)
		return sq.RecordSurfaceSuccess(t.Login, auth, surf, t.Model, now)
	}
	return w.cfg.Quota.RecordSuccess(t.Login, t.Model, now)
}

func (w *Walker) recordHeaders(t route.Resolved, headers http.Header, now time.Time) error {
	if sq, ok := w.cfg.Quota.(surfaceQuotaRecorder); ok {
		auth, surf := w.hopScope(t)
		return sq.RecordSurfaceHeaders(t.Login, auth, surf, t.Model, headers, now)
	}
	return w.cfg.Quota.RecordHeaders(t.Login, t.Model, headers, now)
}

func (w *Walker) recordGateway(t route.Resolved, a meter.GatewayAnswer, now time.Time) bool {
	if sq, ok := w.cfg.Quota.(surfaceQuotaRecorder); ok {
		auth, surf := w.hopScope(t)
		w.report(sq.RecordSurfaceGateway(t.Login, auth, surf, t.Model, a, now))
		return true
	}
	if g, ok := w.cfg.Quota.(gatewayRecorder); ok {
		w.report(g.RecordGateway(t.Login, t.Model, a, now))
		return true
	}
	return false
}

func (w *Walker) record429(t route.Resolved, model route.ModelID, headers http.Header, now time.Time) error {
	if sq, ok := w.cfg.Quota.(surfaceQuotaRecorder); ok {
		auth, surf := w.hopScope(t)
		return sq.RecordSurface429(t.Login, auth, surf, model, headers, now)
	}
	return w.cfg.Quota.Record429(t.Login, model, headers, now)
}

func (w *Walker) recordQuotaExhausted(t route.Resolved, model route.ModelID, reset, now time.Time) error {
	if sq, ok := w.cfg.Quota.(surfaceQuotaRecorder); ok {
		auth, surf := w.hopScope(t)
		return sq.RecordSurfaceQuotaExhausted(t.Login, auth, surf, model, reset, now)
	}
	return w.cfg.Quota.RecordQuotaExhausted(t.Login, model, reset, now)
}

func (w *Walker) recordFailure(t route.Resolved, model route.ModelID, retryAfter time.Duration, now time.Time) error {
	if sq, ok := w.cfg.Quota.(surfaceQuotaRecorder); ok {
		auth, surf := w.hopScope(t)
		return sq.RecordSurfaceFailure(t.Login, auth, surf, model, retryAfter, now)
	}
	return w.cfg.Quota.RecordFailure(t.Login, model, retryAfter, now)
}

func (w *Walker) recordAuthFailure(t route.Resolved, now time.Time) error {
	if sq, ok := w.cfg.Quota.(surfaceQuotaRecorder); ok {
		auth, _ := w.hopScope(t)
		return sq.RecordSurfaceAuthFailure(t.Login, auth, now)
	}
	return w.cfg.Quota.RecordAuthFailure(t.Login, now)
}
