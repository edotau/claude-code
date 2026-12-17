package quota

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
)

// SurfaceScopeKey formats the canonical scope key for Snapshot.SurfaceHolds and SurfaceGateways.
func SurfaceScopeKey(login route.LoginID, auth reach.AuthKind, surface route.Surface) string {
	return string(login) + "|" + string(auth) + "|" + string(surface)
}

func parseSurfaceScopeKey(key string) (route.LoginID, reach.AuthKind, route.Surface, bool) {
	loginPart, rest, ok := strings.Cut(key, "|")
	if !ok {
		return "", "", "", false
	}
	authPart, surfacePart, ok := strings.Cut(rest, "|")
	if !ok || strings.Contains(surfacePart, "|") {
		return "", "", "", false
	}
	login, auth, surface := route.LoginID(loginPart), reach.AuthKind(authPart), route.Surface(surfacePart)
	if !login.Valid() || validateScope(auth, surface) != nil {
		return "", "", "", false
	}
	return login, auth, surface, true
}

func validateScope(auth reach.AuthKind, surface route.Surface) error {
	if auth != "" && !auth.Valid() {
		return fmt.Errorf("quota: invalid auth kind %q", auth)
	}
	if surface != "" && !surface.Valid() {
		return fmt.Errorf("quota: invalid surface %q", surface)
	}
	return nil
}

func matchingScopes(buf *[3]string, login route.LoginID, auth reach.AuthKind, surface route.Surface) []string {
	n := 0
	if auth != "" {
		buf[n] = SurfaceScopeKey(login, auth, "")
		n++
	}
	if surface != "" {
		buf[n] = SurfaceScopeKey(login, "", surface)
		n++
	}
	if auth != "" && surface != "" {
		buf[n] = SurfaceScopeKey(login, auth, surface)
		n++
	}
	return buf[:n]
}

// AvailableSurface checks unscoped login/model holds plus matching auth, surface, and auth+surface hold buckets.
func (s Snapshot) AvailableSurface(
	login route.LoginID, auth reach.AuthKind, surface route.Surface, model route.ModelID, now time.Time,
) (bool, time.Time) {
	until := s.surfaceUntil(login, auth, surface, model)
	if !until.After(now) {
		return true, time.Time{}
	}
	return false, until
}

func (s Snapshot) surfaceUntil(login route.LoginID, auth reach.AuthKind, surface route.Surface, model route.ModelID) time.Time {
	until := bucketUntil(s.Holds[login], model)
	if len(s.SurfaceHolds) > 0 {
		var buf [3]string
		for _, scope := range matchingScopes(&buf, login, auth, surface) {
			if scoped := bucketUntil(s.SurfaceHolds[scope], model); scoped.After(until) {
				until = scoped
			}
		}
	}
	return until
}

// RecentlyHeld distinguishes a recovering cell from one without recent pressure; it never extends a hold.
func (s Snapshot) RecentlyHeld(
	login route.LoginID, auth reach.AuthKind, surface route.Surface, model route.ModelID, now time.Time,
) bool {
	until := s.surfaceUntil(login, auth, surface, model)
	return !until.IsZero() && !until.After(now) && now.Sub(until) < time.Minute
}

// AvailableSurface reads only the captured state across unscoped and matching principal/surface buckets.
func (t *Tracker) AvailableSurface(
	login route.LoginID, auth reach.AuthKind, surface route.Surface, model route.ModelID, now time.Time,
) (bool, time.Time) {
	if t == nil {
		return true, time.Time{}
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.state.AvailableSurface(login, auth, surface, model, now)
}

// RecordSurfaceHold records hold under (login, auth, surface, model), delegating unscoped calls to Holds[login].
func (t *Tracker) RecordSurfaceHold(
	login route.LoginID, auth reach.AuthKind, surface route.Surface, model route.ModelID, hold Hold,
) error {
	if err := validateScope(auth, surface); err != nil {
		return err
	}
	if hold.end().IsZero() {
		return errors.New("quota: hold deadline is required")
	}
	if auth == "" && surface == "" {
		return t.record(login, model, hold)
	}
	scope := SurfaceScopeKey(login, auth, surface)
	return t.mutate(login, model, hold.Seen, func(state *Snapshot) bool {
		return applySurfaceHold(state, scope, model, hold)
	})
}

// RecordSurface429 records a scoped 429 Retry-After cooldown (defaulting to 1m when absent or invalid).
func (t *Tracker) RecordSurface429(
	login route.LoginID, auth reach.AuthKind, surface route.Surface, model route.ModelID, headers http.Header, now time.Time,
) error {
	until := retryUntil(headers.Get("Retry-After"), now, time.Minute)
	return t.RecordSurfaceHold(login, auth, surface, model, Hold{Until: until, Seen: now, Reason: "rate_limit"})
}

// RecordSurfaceQuotaExhausted records a scoped quota hold (scope-wide when model is empty; 30m default reset).
func (t *Tracker) RecordSurfaceQuotaExhausted(
	login route.LoginID, auth reach.AuthKind, surface route.Surface, model route.ModelID, reset, now time.Time,
) error {
	if !reset.After(now) {
		reset = now.Add(30 * time.Minute)
	}
	return t.RecordSurfaceHold(login, auth, surface, model, Hold{Until: reset, Seen: now, Reason: "quota"})
}

// RecordSurfaceHeaders records a scoped hold when upstream rate-limit headers report zero remaining capacity.
func (t *Tracker) RecordSurfaceHeaders(
	login route.LoginID, auth reach.AuthKind, surface route.Surface, model route.ModelID, headers http.Header, now time.Time,
) error {
	if err := validateScope(auth, surface); err != nil {
		return err
	}
	until := headersUntil(headers, now)
	if until.IsZero() {
		return nil
	}
	return t.RecordSurfaceHold(login, auth, surface, model, Hold{Until: until, Seen: now, Reason: "headers"})
}

// RecordSurfaceFailure backs off a failing scoped key with jittered exponential wait (2s..2m, or Retry-After).
func (t *Tracker) RecordSurfaceFailure(
	login route.LoginID, auth reach.AuthKind, surface route.Surface, model route.ModelID, retryAfter time.Duration, now time.Time,
) error {
	if err := validateScope(auth, surface); err != nil {
		return err
	}
	if auth == "" && surface == "" {
		return t.RecordFailure(login, model, retryAfter, now)
	}
	scope := SurfaceScopeKey(login, auth, surface)
	return t.mutate(login, model, now, func(state *Snapshot) bool {
		hold := nextFailureHold(state.SurfaceHolds[scope][model], retryAfter, now)
		return setSurfaceHold(state, scope, model, hold)
	})
}

// RecordSurfaceAuthFailure holds one auth principal on login for 5m after 401/403 without blocking sibling principals.
func (t *Tracker) RecordSurfaceAuthFailure(login route.LoginID, auth reach.AuthKind, now time.Time) error {
	if auth == "" {
		return t.RecordAuthFailure(login, now)
	}
	if err := validateScope(auth, ""); err != nil {
		return err
	}
	scope := SurfaceScopeKey(login, auth, "")
	return t.mutate(login, "", now, func(state *Snapshot) bool {
		hold := state.SurfaceHolds[scope][""]
		hold.Own, hold.OwnReason, hold.Strikes, hold.Seen = now.Add(authHold), ReasonAuth, 0, now
		return setSurfaceHold(state, scope, "", hold)
	})
}

// RecordSurfaceSuccess clears failure and auth backoffs across matching scoped buckets and unscoped Holds[login].
func (t *Tracker) RecordSurfaceSuccess(
	login route.LoginID, auth reach.AuthKind, surface route.Surface, model route.ModelID, now time.Time,
) error {
	if t == nil {
		return nil
	}
	if err := validateScope(auth, surface); err != nil {
		return err
	}
	if auth == "" && surface == "" {
		return t.RecordSuccess(login, model, now)
	}
	_ = t.Refresh()
	t.mu.RLock()
	held := clearableSurface(t.state, login, auth, surface, model)
	t.mu.RUnlock()
	if !held {
		return nil
	}
	return t.mutate(login, model, now, func(state *Snapshot) bool {
		return clearSurfaceOwn(state, login, auth, surface, model, now)
	})
}

func clearableSurface(
	state Snapshot, login route.LoginID, auth reach.AuthKind, surface route.Surface, model route.ModelID,
) bool {
	if clearableBucket(state.Holds[login], model) {
		return true
	}
	var buf [3]string
	for _, scope := range matchingScopes(&buf, login, auth, surface) {
		if clearableBucket(state.SurfaceHolds[scope], model) {
			return true
		}
	}
	return false
}

func clearSurfaceOwn(
	state *Snapshot, login route.LoginID, auth reach.AuthKind, surface route.Surface, model route.ModelID, now time.Time,
) bool {
	changed := clearLoginOwn(state, login, model, now)
	var buf [3]string
	for _, scope := range matchingScopes(&buf, login, auth, surface) {
		next, ok := clearBucketOwn(state.SurfaceHolds[scope], model, now)
		if !ok {
			continue
		}
		if len(next) == 0 {
			delete(state.SurfaceHolds, scope)
		} else {
			state.SurfaceHolds[scope] = next
		}
		changed = true
	}
	if len(state.SurfaceHolds) == 0 {
		state.SurfaceHolds = nil
	}
	return changed
}

func applySurfaceHold(state *Snapshot, scope string, model route.ModelID, hold Hold) bool {
	if state.Holds == nil {
		*state = emptyState()
	}
	merged, ok := mergeHold(state.SurfaceHolds[scope][model], hold)
	if !ok {
		return false
	}
	if state.SurfaceHolds == nil {
		state.SurfaceHolds = make(map[string]map[route.ModelID]Hold)
	}
	if state.SurfaceHolds[scope] == nil {
		state.SurfaceHolds[scope] = make(map[route.ModelID]Hold)
	}
	state.SurfaceHolds[scope][model] = merged
	return true
}

func setSurfaceHold(state *Snapshot, scope string, model route.ModelID, hold Hold) bool {
	if state.Holds == nil {
		*state = emptyState()
	}
	if state.SurfaceHolds == nil {
		state.SurfaceHolds = make(map[string]map[route.ModelID]Hold)
	}
	if state.SurfaceHolds[scope] == nil {
		state.SurfaceHolds[scope] = make(map[route.ModelID]Hold)
	}
	state.SurfaceHolds[scope][model] = hold
	return true
}
