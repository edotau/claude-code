// Package quota tracks observed login/model cooldowns; reads never refresh state or consult the clock.
package quota

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/provider/routing"
)

// Hold is an observed denial, not a proactive budget restriction.
type Hold struct {
	Until  time.Time `json:"until"`
	Seen   time.Time `json:"seen"`
	Reason string    `json:"reason"`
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

func (t *Tracker) record(login route.LoginID, model route.ModelID, hold Hold) error {
	if t == nil || !login.Valid() || (model != "" && !model.Valid()) || hold.Seen.IsZero() {
		return errors.New("quota: tracker, valid login/model and observation time are required")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.path == "" {
		applyHold(&t.state, login, model, hold)
		return nil
	}
	return routing.WithFileLock(t.path+".lock", func() error {
		state, err := readState(t.path)
		if err != nil {
			return err
		}
		applyHold(&state, login, model, hold)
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

func applyHold(state *Snapshot, login route.LoginID, model route.ModelID, hold Hold) {
	if state.Holds == nil {
		*state = emptyState()
	}
	if state.Holds[login] == nil {
		state.Holds[login] = make(map[route.ModelID]Hold)
	}
	if previous := state.Holds[login][model]; previous.Until.After(hold.Until) {
		return
	}
	state.Holds[login][model] = hold
}

func retryUntil(value string, now time.Time, fallback time.Duration) time.Time {
	value = strings.TrimSpace(value)
	seconds, err := strconv.ParseFloat(value, 64)
	if err == nil && !math.IsNaN(seconds) && seconds >= 0 && seconds < float64(math.MaxInt64)/1e9 {
		return now.Add(time.Duration(seconds * float64(time.Second)))
	}
	if at, err := http.ParseTime(value); err == nil && at.After(now) {
		return at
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
