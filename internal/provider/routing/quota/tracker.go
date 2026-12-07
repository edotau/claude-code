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

// Hold is an observed denial, not a proactive budget restriction.
type Hold struct {
	Until   time.Time `json:"until"`
	Seen    time.Time `json:"seen"`
	Reason  string    `json:"reason"`
	Strikes int       `json:"strikes,omitempty"` // consecutive failures behind a failure hold
}

// Snapshot is detached state. The empty model key denotes a login-wide hold.
type Snapshot struct {
	Schema int                                      `json:"schema"`
	Holds  map[route.LoginID]map[route.ModelID]Hold `json:"holds"`
}

// Tracker reads an in-memory snapshot; Refresh and Record methods are the only persistence operations.
type Tracker struct {
	mu    sync.RWMutex
	path  string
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

// Refresh reloads the atomic file without changing it. Missing files mean no observed cooldowns.
func (t *Tracker) Refresh() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.path == "" {
		return nil
	}
	state, err := readState(t.path)
	if err == nil {
		t.state = state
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
		for model, hold := range models {
			if (model != "" && !model.Valid()) || hold.Until.IsZero() {
				return fmt.Errorf("quota state: invalid hold for %s/%s", login, model)
			}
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
	return out
}

// Available returns the later login-wide/model deadline; expiration is exact at now == deadline.
func (s Snapshot) Available(login route.LoginID, model route.ModelID, now time.Time) (bool, time.Time) {
	until := s.Holds[login][""].Until
	if modelUntil := s.Holds[login][model].Until; modelUntil.After(until) {
		until = modelUntil
	}
	if !until.After(now) {
		return true, time.Time{}
	}
	return false, until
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
	var until time.Time
	for _, resource := range []string{"requests", "tokens"} {
		remaining, err := strconv.ParseFloat(headers.Get("X-Ratelimit-Remaining-"+resource), 64)
		if err != nil || math.IsNaN(remaining) || math.IsInf(remaining, 0) || remaining > 0 {
			continue
		}
		reset := resetUntil(headers.Get("X-Ratelimit-Reset-"+resource), now)
		if reset.After(until) {
			until = reset
		}
	}
	if until.IsZero() {
		return nil
	}
	return t.record(login, model, Hold{Until: until, Seen: now, Reason: "headers"})
}

// RecordFailure backs off a failing key: 2s doubling per consecutive failure up to 2m, jittered; Retry-After wins.
func (t *Tracker) RecordFailure(login route.LoginID, model route.ModelID, retryAfter time.Duration, now time.Time) error {
	return t.mutate(login, model, now, func(state *Snapshot) bool {
		prev := state.Holds[login][model]
		if prev.Until.After(now) && prev.Reason != ReasonFailure && prev.Reason != ReasonAuth {
			return false // the provider's own hold already covers the key; a success must not clear it as ours
		}
		strikes := 1
		if prev.Reason == ReasonFailure && !now.After(prev.Until.Add(failureMax)) {
			strikes = prev.Strikes + 1
		}
		// Concurrent calls failing inside one hold are one failure, so a burst does not jump to the cap.
		if prev.Reason == ReasonFailure && prev.Until.After(now) {
			strikes = prev.Strikes
		}
		until := now.Add(max(failureWait(strikes), retryAfter))
		return applyHold(state, login, model, Hold{Until: until, Seen: now, Reason: ReasonFailure, Strikes: strikes})
	})
}

// RecordAuthFailure holds a login five minutes after a 401/403, so it is retried without a manual check.
func (t *Tracker) RecordAuthFailure(login route.LoginID, now time.Time) error {
	return t.record(login, "", Hold{Until: now.Add(authHold), Seen: now, Reason: ReasonAuth})
}

// RecordSuccess clears failure and auth holds on the key and its login; it writes nothing when none is held.
func (t *Tracker) RecordSuccess(login route.LoginID, model route.ModelID, now time.Time) error {
	if t == nil {
		return nil
	}
	_ = t.Refresh() // another process may have written the hold; an unreadable file leaves the last snapshot
	t.mu.RLock()
	held := clearable(t.state, login, model)
	t.mu.RUnlock()
	if !held {
		return nil
	}
	return t.mutate(login, model, now, func(state *Snapshot) bool {
		if !clearable(*state, login, model) {
			return false
		}
		next := maps.Clone(state.Holds[login])
		for _, key := range []route.ModelID{"", model} {
			if r := next[key].Reason; r == ReasonFailure || r == ReasonAuth {
				delete(next, key)
			}
		}
		state.Holds[login] = next
		if len(next) == 0 {
			delete(state.Holds, login)
		}
		return true
	})
}

func clearable(state Snapshot, login route.LoginID, model route.ModelID) bool {
	for _, key := range []route.ModelID{"", model} {
		if r := state.Holds[login][key].Reason; r == ReasonFailure || r == ReasonAuth {
			return true
		}
	}
	return false
}

// failureWait is the capped doubling for the nth consecutive failure, jittered down by up to a quarter.
func failureWait(strikes int) time.Duration {
	wait := min(failureBase<<min(max(strikes-1, 0), 10), failureMax)
	return wait*3/4 + rand.N(wait/4+1)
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
			return nil
		}
		raw, err := json.Marshal(state)
		if err != nil {
			return err
		}
		if err := fsx.WriteAtomic(t.path, append(raw, '\n'), 0o600); err != nil {
			return err
		}
		t.state = state
		return nil
	})
}

func applyHold(state *Snapshot, login route.LoginID, model route.ModelID, hold Hold) bool {
	if state.Holds == nil {
		*state = emptyState()
	}
	if state.Holds[login] == nil {
		state.Holds[login] = make(map[route.ModelID]Hold)
	}
	if previous := state.Holds[login][model]; previous.Until.After(hold.Until) {
		return false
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
