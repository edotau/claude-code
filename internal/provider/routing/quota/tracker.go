// Package quota tracks observed login/model cooldowns; reads never refresh state or consult the clock.
package quota

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/routing"
)

// Hold reasons written by the failure cooldowns; a success on the key clears only these.
const (
	ReasonFailure = "failure"
	ReasonAuth    = "auth"
)

const (
	failureBase = 2 * time.Second
	failureMax  = 2 * time.Minute
	authHold    = 5 * time.Minute
)

// Hold is an observed denial, not a proactive budget restriction. Until and Reason are what the provider stated;
// Own is the harness's own backoff after a failure, kept apart so a success clears it and nothing the provider said.
type Hold struct {
	Until     time.Time `json:"until,omitzero"`
	Seen      time.Time `json:"seen"`
	Reason    string    `json:"reason,omitempty"`
	Own       time.Time `json:"own_until,omitzero"`
	OwnReason string    `json:"own_reason,omitempty"` // ReasonFailure or ReasonAuth
	Strikes   int       `json:"strikes,omitempty"`    // consecutive failures behind Own
}

// end is when the key is free again: the later of the provider's hold and the harness's own backoff.
func (h Hold) end() time.Time {
	if h.Own.After(h.Until) {
		return h.Own
	}
	return h.Until
}

// Snapshot is detached state. The empty model key denotes a login-wide or scope-wide hold.
type Snapshot struct {
	Schema int                                      `json:"schema"`
	Holds  map[route.LoginID]map[route.ModelID]Hold `json:"holds"`
	// SurfaceHolds scopes holds by SurfaceScopeKey(login, auth, surface) so principals and surfaces stay isolated.
	SurfaceHolds map[string]map[route.ModelID]Hold `json:"surface_holds,omitempty"`
	// Subscriptions holds each subscription login's last limit reading and counters; absent for other logins.
	Subscriptions map[route.LoginID]Subscription `json:"subscriptions,omitempty"`
	// Gateways holds each AI Gateway login's last refused reading; absent for every other provider's logins.
	Gateways map[route.LoginID]Gateway `json:"gateways,omitempty"`
	// SurfaceGateways holds each scoped gateway cell's last refused reading, keyed by SurfaceScopeKey.
	SurfaceGateways map[string]Gateway `json:"surface_gateways,omitempty"`
}

type fileStamp struct {
	set    bool
	exists bool
	modNS  int64
	size   int64
}

func statStamp(path string) fileStamp {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{set: true, exists: false}
	}
	return fileStamp{set: true, exists: true, modNS: info.ModTime().UnixNano(), size: info.Size()}
}

// Tracker reads an in-memory snapshot; Refresh and Record methods are the only persistence operations.
type Tracker struct {
	mu    sync.RWMutex
	path  string
	stamp fileStamp
	state Snapshot
}

// NewTracker explicitly loads a state file; an empty path creates an in-memory tracker.
func NewTracker(path string) (*Tracker, error) {
	t := &Tracker{path: path, state: emptyState()}
	if err := t.Refresh(); err != nil {
		return nil, err
	}
	return t, nil
}

func emptyState() Snapshot {
	return Snapshot{Schema: 1, Holds: make(map[route.LoginID]map[route.ModelID]Hold)}
}

// Refresh reloads the atomic file when its stat stamp changed. Missing files mean no observed cooldowns.
func (t *Tracker) Refresh() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.path == "" {
		return nil
	}
	stamp := statStamp(t.path)
	if t.stamp.set && t.stamp == stamp {
		return nil
	}
	state, err := readState(t.path)
	if err == nil {
		t.state = state
		t.stamp = stamp
	}
	return err
}

func readState(path string) (Snapshot, error) {
	state := emptyState()
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	state = Snapshot{}
	if err := json.Unmarshal(raw, &state); err != nil {
		return state, fmt.Errorf("quota state: %w", err)
	}
	if state.Schema != 1 {
		return state, fmt.Errorf("quota state: unsupported schema %d", state.Schema)
	}
	if state.Holds == nil {
		state.Holds = emptyState().Holds
	}
	return state, validateState(state)
}

func validateState(state Snapshot) error {
	for login, models := range state.Holds {
		if !login.Valid() {
			return fmt.Errorf("quota state: invalid login %q", login)
		}
		if err := validateModelHolds(string(login), models); err != nil {
			return err
		}
	}
	for scope, models := range state.SurfaceHolds {
		if _, _, _, ok := parseSurfaceScopeKey(scope); !ok {
			return fmt.Errorf("quota state: invalid surface scope %q", scope)
		}
		if err := validateModelHolds(scope, models); err != nil {
			return err
		}
	}
	return nil
}

func validateModelHolds(bucket string, models map[route.ModelID]Hold) error {
	for model, hold := range models {
		if (model != "" && !model.Valid()) || hold.end().IsZero() {
			return fmt.Errorf("quota state: invalid hold for %s/%s", bucket, model)
		}
	}
	return nil
}

// Snapshot copies the complete state under one lock, without any disk or clock reads.
func (t *Tracker) Snapshot() Snapshot {
	out := emptyState()
	if t == nil {
		return out
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	for login, models := range t.state.Holds {
		out.Holds[login] = maps.Clone(models)
	}
	if len(t.state.SurfaceHolds) > 0 {
		out.SurfaceHolds = make(map[string]map[route.ModelID]Hold, len(t.state.SurfaceHolds))
		for scope, models := range t.state.SurfaceHolds {
			out.SurfaceHolds[scope] = maps.Clone(models)
		}
	}
	out.Subscriptions = maps.Clone(t.state.Subscriptions)
	out.Gateways = maps.Clone(t.state.Gateways)
	out.SurfaceGateways = maps.Clone(t.state.SurfaceGateways)
	return out
}

// Available returns the later login-wide/model deadline; expiration is exact at now == deadline.
func (s Snapshot) Available(login route.LoginID, model route.ModelID, now time.Time) (bool, time.Time) {
	until := bucketUntil(s.Holds[login], model)
	if !until.After(now) {
		return true, time.Time{}
	}
	return false, until
}

func bucketUntil(models map[route.ModelID]Hold, model route.ModelID) time.Time {
	until := models[""].end()
	if modelUntil := models[model].end(); modelUntil.After(until) {
		until = modelUntil
	}
	return until
}

// Available reads only the captured state. Call Refresh explicitly to observe another process's writes.
func (t *Tracker) Available(login route.LoginID, model route.ModelID, now time.Time) (bool, time.Time) {
	if t == nil {
		return true, time.Time{}
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.state.Available(login, model, now)
}

// Record429 honors Retry-After (seconds or HTTP date), with a one-minute default when it is absent or invalid.
func (t *Tracker) Record429(login route.LoginID, model route.ModelID, headers http.Header, now time.Time) error {
	until := retryUntil(headers.Get("Retry-After"), now, time.Minute)
	return t.record(login, model, Hold{Until: until, Seen: now, Reason: "rate_limit"})
}

// RecordQuotaExhausted applies to the whole login when model is empty; an unknown reset defaults to 30 minutes.
func (t *Tracker) RecordQuotaExhausted(login route.LoginID, model route.ModelID, reset, now time.Time) error {
	if !reset.After(now) {
		reset = now.Add(30 * time.Minute)
	}
	return t.record(login, model, Hold{Until: reset, Seen: now, Reason: "quota"})
}

// RecordHeaders observes zero remaining requests or tokens, even on a successful upstream response.
func (t *Tracker) RecordHeaders(login route.LoginID, model route.ModelID, headers http.Header, now time.Time) error {
	until := headersUntil(headers, now)
	if until.IsZero() {
		return nil
	}
	return t.record(login, model, Hold{Until: until, Seen: now, Reason: "headers"})
}

func headersUntil(headers http.Header, now time.Time) time.Time {
	var until time.Time
	for _, resource := range []string{"requests", "tokens"} {
		remaining, err := strconv.ParseFloat(headers.Get("X-Ratelimit-Remaining-"+resource), 64)
		if err != nil || math.IsNaN(remaining) || math.IsInf(remaining, 0) || remaining > 0 {
			continue
		}
		if reset := resetUntil(headers.Get("X-Ratelimit-Reset-"+resource), now); reset.After(until) {
			until = reset
		}
	}
	return until
}

// RecordFailure backs off a failing key: 2s doubling per consecutive failure up to 2m, jittered; Retry-After wins.
func (t *Tracker) RecordFailure(login route.LoginID, model route.ModelID, retryAfter time.Duration, now time.Time) error {
	return t.mutate(login, model, now, func(state *Snapshot) bool {
		hold := nextFailureHold(state.Holds[login][model], retryAfter, now)
		return setHold(state, login, model, hold)
	})
}

func nextFailureHold(hold Hold, retryAfter time.Duration, now time.Time) Hold {
	strikes := 1
	switch {
	case hold.OwnReason != ReasonFailure:
	case hold.Own.After(now): // calls failing inside one backoff are one failure, so a burst does not reach the cap
		strikes = hold.Strikes
	case !now.After(hold.Own.Add(failureMax)):
		strikes = hold.Strikes + 1
	}
	own := now.Add(max(failureWait(strikes), retryAfter))
	if own.Before(hold.Own) {
		own = hold.Own
	}
	hold.Own, hold.OwnReason, hold.Strikes, hold.Seen = own, ReasonFailure, strikes, now
	return hold
}

// RecordAuthFailure holds a login five minutes after a 401/403, so it is retried without a manual check.
func (t *Tracker) RecordAuthFailure(login route.LoginID, now time.Time) error {
	return t.mutate(login, "", now, func(state *Snapshot) bool {
		hold := state.Holds[login][""]
		hold.Own, hold.OwnReason, hold.Strikes, hold.Seen = now.Add(authHold), ReasonAuth, 0, now
		return setHold(state, login, "", hold)
	})
}

// RecordSuccess clears failure and auth holds on the key and its login; it writes nothing when none is held.
func (t *Tracker) RecordSuccess(login route.LoginID, model route.ModelID, now time.Time) error {
	if t == nil {
		return nil
	}
	_ = t.Refresh() // another process may have written the hold; an unreadable file leaves the last snapshot
	t.mu.RLock()
	held := clearableBucket(t.state.Holds[login], model)
	t.mu.RUnlock()
	if !held {
		return nil
	}
	return t.mutate(login, model, now, func(state *Snapshot) bool {
		return clearLoginOwn(state, login, model, now)
	})
}

func clearLoginOwn(state *Snapshot, login route.LoginID, model route.ModelID, now time.Time) bool {
	next, ok := clearBucketOwn(state.Holds[login], model, now)
	if !ok {
		return false
	}
	if len(next) == 0 {
		delete(state.Holds, login)
	} else {
		state.Holds[login] = next
	}
	return true
}

func clearableBucket(models map[route.ModelID]Hold, model route.ModelID) bool {
	return models[""].OwnReason != "" || (model != "" && models[model].OwnReason != "")
}

func clearBucketOwn(models map[route.ModelID]Hold, model route.ModelID, now time.Time) (map[route.ModelID]Hold, bool) {
	if !clearableBucket(models, model) {
		return models, false
	}
	next := maps.Clone(models)
	for _, key := range []route.ModelID{"", model} {
		hold := next[key]
		if hold.OwnReason == "" {
			continue
		}
		hold.Own, hold.OwnReason, hold.Strikes = time.Time{}, "", 0
		if next[key] = hold; !hold.Until.After(now) {
			delete(next, key) // nothing the provider stated is still running
		}
	}
	return next, true
}

// failureWait is the capped doubling for the nth consecutive failure, jittered down by up to a quarter.
func failureWait(strikes int) time.Duration {
	wait := min(failureBase<<min(max(strikes-1, 0), 10), failureMax)
	return wait*3/4 + rand.N(wait/4+1)
}

// PurgeLegacyDatabricks drops retired ai-gateway·*, gw-*, and unconfigured Databricks login buckets from quota.json.
func (t *Tracker) PurgeLegacyDatabricks(keep map[route.ProfileID]bool) (int, error) {
	if t == nil {
		return 0, nil
	}
	removed := 0
	err := t.mutate(route.ProviderDatabricks.Login("dev"), "", time.Now().UTC(), func(state *Snapshot) bool {
		removed = pruneLegacyDatabricksState(state, keep)
		return removed > 0
	})
	return removed, err
}

func pruneLegacyDatabricksState(state *Snapshot, keep map[route.ProfileID]bool) int {
	removed := 0
	for login := range state.Holds {
		if isLegacyDatabricksLogin(login, keep) {
			delete(state.Holds, login)
			removed++
		}
	}
	for login := range state.Gateways {
		if isLegacyDatabricksLogin(login, keep) {
			delete(state.Gateways, login)
			removed++
		}
	}
	for login := range state.Subscriptions {
		if isLegacyDatabricksLogin(login, keep) {
			delete(state.Subscriptions, login)
			removed++
		}
	}
	for scope := range state.SurfaceHolds {
		if login, _, _, ok := parseSurfaceScopeKey(scope); ok && isLegacyDatabricksLogin(login, keep) {
			delete(state.SurfaceHolds, scope)
			removed++
		}
	}
	for scope := range state.SurfaceGateways {
		if login, _, _, ok := parseSurfaceScopeKey(scope); ok && isLegacyDatabricksLogin(login, keep) {
			delete(state.SurfaceGateways, scope)
			removed++
		}
	}
	return removed
}

func isLegacyDatabricksLogin(login route.LoginID, keep map[route.ProfileID]bool) bool {
	if login.Provider() == route.ProviderAIGateway {
		return true
	}
	if login.Provider() != route.ProviderDatabricks {
		return false // a gw-* profile under another provider is that provider's own
	}
	return strings.HasPrefix(string(login.Profile()), "gw-") || (len(keep) > 0 && !keep[login.Profile()])
}

func (t *Tracker) record(login route.LoginID, model route.ModelID, hold Hold) error {
	return t.mutate(login, model, hold.Seen, func(state *Snapshot) bool {
		return applyHold(state, login, model, hold)
	})
}

// mutate applies fn to the freshest state under the file lock and persists it when fn reports a change.
func (t *Tracker) mutate(login route.LoginID, model route.ModelID, seen time.Time, fn func(*Snapshot) bool) error {
	if t == nil || !login.Valid() || (model != "" && !model.Valid()) || seen.IsZero() {
		return errors.New("quota: tracker, valid login/model and observation time are required")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.path == "" {
		fn(&t.state)
		return nil
	}
	return routing.WithFileLock(t.path+".lock", func() error {
		state, err := readState(t.path)
		if err != nil {
			return err
		}
		if !fn(&state) {
			t.state = state
			t.stamp = statStamp(t.path)
			return nil
		}
		raw, err := json.Marshal(state)
		if err != nil {
			return err
		}
		if err := fsx.WriteAtomicNoSync(t.path, append(raw, '\n'), 0o600); err != nil {
			return err
		}
		t.state = state
		t.stamp = statStamp(t.path)
		return nil
	})
}

func applyHold(state *Snapshot, login route.LoginID, model route.ModelID, hold Hold) bool {
	if state.Holds == nil {
		*state = emptyState()
	}
	merged, ok := mergeHold(state.Holds[login][model], hold)
	if !ok {
		return false
	}
	if state.Holds[login] == nil {
		state.Holds[login] = make(map[route.ModelID]Hold)
	}
	state.Holds[login][model] = merged
	return true
}

func mergeHold(previous, hold Hold) (Hold, bool) {
	if hold.Own.IsZero() {
		if hold.Until.IsZero() || previous.Until.After(hold.Until) {
			return previous, false
		}
		hold.Own, hold.OwnReason, hold.Strikes = previous.Own, previous.OwnReason, previous.Strikes // ours stays as it was
		return hold, true
	}
	if hold.Until.IsZero() || previous.Until.After(hold.Until) {
		hold.Until, hold.Reason = previous.Until, previous.Reason
	}
	if previous.Own.After(hold.Own) {
		hold.Own, hold.OwnReason, hold.Strikes = previous.Own, previous.OwnReason, previous.Strikes
	}
	return hold, hold != previous
}

// setHold stores hold whole; the caller changed only the harness's own backoff fields.
func setHold(state *Snapshot, login route.LoginID, model route.ModelID, hold Hold) bool {
	if state.Holds == nil {
		*state = emptyState()
	}
	if state.Holds[login] == nil {
		state.Holds[login] = make(map[route.ModelID]Hold)
	}
	state.Holds[login][model] = hold
	return true
}

// retryUntil reads Retry-After through inventory.ParseRetryAfter, so a huge value is clamped to 24 hours.
func retryUntil(value string, now time.Time, fallback time.Duration) time.Time {
	if wait := inventory.ParseRetryAfter(value, now); wait > 0 {
		return now.Add(wait)
	}
	if seconds, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil && seconds == 0 {
		return now
	}
	return now.Add(fallback)
}

func resetUntil(value string, now time.Time) time.Time {
	value = strings.TrimSpace(value)
	if duration, err := time.ParseDuration(value); err == nil && duration > 0 {
		return now.Add(duration)
	}
	if at, err := time.Parse(time.RFC3339, value); err == nil && at.After(now) {
		return at
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if at := time.Unix(seconds, 0); at.After(now) {
			return at
		}
	}
	return retryUntil(value, now, time.Minute)
}
