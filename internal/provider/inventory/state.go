// Package inventory persists login state and served listings and derives the closed reach inventory from them.
package inventory

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

// stateSchema is the only login-state document version this build reads or writes.
const stateSchema = 1

// ErrNewerSchema reports a state or cache file written by a newer build; it is never overwritten.
var ErrNewerSchema = errors.New("inventory: file schema is newer than this build supports")

// stateDoc is the on-disk login-state document.
type stateDoc struct {
	Schema int                                `json:"schema"`
	Logins map[route.LoginID]reach.LoginState `json:"logins"`
}

type cachedStateFile struct {
	modNS  int64
	size   int64
	logins map[route.LoginID]reach.LoginState
}

var (
	stateFilesMu sync.Mutex
	stateFiles   = map[string]cachedStateFile{}
)

// StateStore keeps every login's state in one file; the mutex serializes read-modify-write within this process.
type StateStore struct {
	path string
	mu   sync.Mutex
}

// NewStateStore returns a store over path; nothing is read until the first call.
func NewStateStore(path string) *StateStore {
	return &StateStore{path: path}
}

// Path returns the file the store reads and writes.
func (s *StateStore) Path() string { return s.path }

// Load returns every stored login state; a missing file is an empty map, not an error.
func (s *StateStore) Load() (map[route.LoginID]reach.LoginState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.load()
}

// Save atomically replaces the file with logins.
func (s *StateStore) Save(logins map[route.LoginID]reach.LoginState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.save(logins)
}

// Update applies fn to the stored state of login, creating an unknown-health record when none exists.
func (s *StateStore) Update(login route.LoginID, fn func(*reach.LoginState)) error {
	if !login.Valid() {
		return fmt.Errorf("update login state: invalid login %q", login)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	logins, err := s.load()
	if err != nil {
		return err
	}
	st, ok := logins[login]
	if !ok {
		st = reach.LoginState{Login: login, Provider: login.Provider(), Profile: login.Profile(), Health: reach.HealthUnknown}
	}
	fn(&st)
	logins[login] = st
	return s.save(logins)
}

// MarkModelCooldown holds model for every agent on login until the given time (C10: model holds are agent-independent).
func (s *StateStore) MarkModelCooldown(
	login route.LoginID, model route.ModelID, statusCode int, reason string, until time.Time,
) error {
	if !model.Valid() {
		return fmt.Errorf("mark model cooldown: invalid model %q", model)
	}
	held := cooldownState(statusCode, reason, until, time.Now().UTC())
	return s.Update(login, func(st *reach.LoginState) {
		if st.Models == nil {
			st.Models = make(map[route.ModelID]reach.RouteState)
		}
		st.Models[model] = held
		st.UpdatedAt = held.UpdatedAt
	})
}

// ClearModelCooldown drops a stored model cooldown on login without touching the file when no hold exists.
func (s *StateStore) ClearModelCooldown(login route.LoginID, model route.ModelID) error {
	if !login.Valid() {
		return fmt.Errorf("clear model cooldown: invalid login %q", login)
	}
	if !model.Valid() {
		return fmt.Errorf("clear model cooldown: invalid model %q", model)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	logins, err := s.load()
	if err != nil {
		return err
	}
	st, ok := logins[login]
	if !ok {
		return nil
	}
	if _, held := st.Models[model]; !held {
		return nil
	}
	delete(st.Models, model)
	st.UpdatedAt = time.Now().UTC()
	logins[login] = st
	return s.save(logins)
}

// MarkRouteCooldown holds one agent-specific route on login; the route must belong to that login.
func (s *StateStore) MarkRouteCooldown(
	login route.LoginID, rid route.RouteID, statusCode int, reason string, until time.Time,
) error {
	if !rid.Valid() {
		return fmt.Errorf("mark route cooldown: invalid route %q", rid)
	}
	if rid.Login() != login {
		return fmt.Errorf("mark route cooldown: route %q is not under login %q", rid, login)
	}
	held := cooldownState(statusCode, reason, until, time.Now().UTC())
	return s.Update(login, func(st *reach.LoginState) {
		if st.Routes == nil {
			st.Routes = make(map[route.RouteID]reach.RouteState)
		}
		st.Routes[rid] = held
		st.UpdatedAt = held.UpdatedAt
	})
}

func cooldownState(statusCode int, reason string, until, now time.Time) reach.RouteState {
	return reach.RouteState{
		Healthy: false, Reason: reason, StatusCode: statusCode, CooldownUntil: until.UTC(), UpdatedAt: now,
	}
}

// IsModelHealthy reports false only for an active model hold; an unhealthy row without a live cooldown does not block.
func IsModelHealthy(st reach.LoginState, model route.ModelID, now time.Time) (bool, string) {
	row, ok := st.Models[model]
	if !ok {
		return true, ""
	}
	return checkHold("model "+string(model), row, now)
}

// IsModelDeprecated reports a live model hold the provider gave as deprecated; listings leave such a model out.
func IsModelDeprecated(st reach.LoginState, model route.ModelID, now time.Time) bool {
	row, ok := st.Models[model]
	return ok && !row.Healthy && row.Reason == ReasonDeprecated && now.Before(row.CooldownUntil)
}

// IsRouteHealthy checks the login-wide model hold first, then the agent-specific route hold.
func IsRouteHealthy(st reach.LoginState, rid route.RouteID, model route.ModelID, now time.Time) (bool, string) {
	if ok, why := IsModelHealthy(st, model, now); !ok {
		return false, why
	}
	row, ok := st.Routes[rid]
	if !ok {
		return true, ""
	}
	return checkHold("route "+string(rid), row, now)
}

func checkHold(subject string, row reach.RouteState, now time.Time) (bool, string) {
	if row.Healthy || row.CooldownUntil.IsZero() || !now.Before(row.CooldownUntil) {
		return true, ""
	}
	why := subject + " cooling until " + row.CooldownUntil.UTC().Format(time.RFC3339)
	if row.StatusCode != 0 {
		why += fmt.Sprintf(" (HTTP %d)", row.StatusCode)
	}
	if row.Reason != "" {
		why += ": " + row.Reason
	}
	return false, why
}

func (s *StateStore) load() (map[route.LoginID]reach.LoginState, error) {
	info, err := os.Stat(s.path)
	if errors.Is(err, os.ErrNotExist) {
		dropCachedStateFile(s.path)
		return make(map[route.LoginID]reach.LoginState), nil
	}
	if err != nil {
		return nil, fmt.Errorf("stat login state %q: %w", s.path, err)
	}
	modNS, size := info.ModTime().UnixNano(), info.Size()
	stateFilesMu.Lock()
	if hit, ok := stateFiles[s.path]; ok && hit.modNS == modNS && hit.size == size {
		cloned := cloneLoginStates(hit.logins)
		stateFilesMu.Unlock()
		return cloned, nil
	}
	stateFilesMu.Unlock()
	logins, err := decodeStateFile(s.path)
	if err != nil {
		return nil, err
	}
	storeCachedStateFile(s.path, modNS, size, logins)
	return cloneLoginStates(logins), nil
}

func decodeStateFile(path string) (map[route.LoginID]reach.LoginState, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return make(map[route.LoginID]reach.LoginState), nil
	}
	if err != nil {
		return nil, fmt.Errorf("read login state %q: %w", path, err)
	}
	var doc stateDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("decode login state %q: %w", path, err)
	}
	if doc.Schema > stateSchema {
		return nil, fmt.Errorf("login state %q schema %d: %w", path, doc.Schema, ErrNewerSchema)
	}
	if doc.Logins == nil {
		doc.Logins = make(map[route.LoginID]reach.LoginState)
	}
	return doc.Logins, nil
}

func cloneLoginStates(src map[route.LoginID]reach.LoginState) map[route.LoginID]reach.LoginState {
	out := make(map[route.LoginID]reach.LoginState, len(src))
	for k, st := range src {
		st.Models = maps.Clone(st.Models)
		st.Routes = maps.Clone(st.Routes)
		out[k] = st
	}
	return out
}

func storeCachedStateFile(path string, modNS, size int64, logins map[route.LoginID]reach.LoginState) {
	stateFilesMu.Lock()
	stateFiles[path] = cachedStateFile{modNS: modNS, size: size, logins: cloneLoginStates(logins)}
	stateFilesMu.Unlock()
}

func dropCachedStateFile(path string) {
	stateFilesMu.Lock()
	delete(stateFiles, path)
	stateFilesMu.Unlock()
}

func (s *StateStore) save(logins map[route.LoginID]reach.LoginState) error {
	doc := stateDoc{Schema: stateSchema, Logins: maps.Clone(logins)}
	if doc.Logins == nil {
		doc.Logins = make(map[route.LoginID]reach.LoginState)
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("encode login state: %w", err)
	}
	if err := fsx.WriteAtomic(s.path, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("write login state: %w", err)
	}
	if info, err := os.Stat(s.path); err == nil {
		storeCachedStateFile(s.path, info.ModTime().UnixNano(), info.Size(), doc.Logins)
	} else {
		dropCachedStateFile(s.path)
	}
	return nil
}
