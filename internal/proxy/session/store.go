// Package session is the proxy's live registry of minted cct_ session tokens; it never stores a token value.
package session

import (
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/auth"
)

// ErrRevoked means the token was valid but has been revoked or its bound process is gone.
var ErrRevoked = errors.New("session: token revoked")

// aliveRecheck bounds how often the bound process is probed, since each probe runs ps.
const aliveRecheck = 30 * time.Second

// Signer mints and verifies cct_ tokens; *auth.SessionSigner satisfies it.
type Signer interface {
	Mint(claims auth.SessionClaims) (string, error)
	Verify(token string) (auth.SessionClaims, error)
}

// Entry is one live session, keyed by its nonce; it holds attribution only.
type Entry struct {
	Nonce    string            `json:"nonce"`
	Agent    route.AgentID     `json:"agent,omitempty"`
	Dispatch string            `json:"dispatch,omitempty"`
	Profiles []route.ProfileID `json:"profiles"`
	PID      int               `json:"pid"`
	Minted   time.Time         `json:"minted"`
	Expires  time.Time         `json:"expires"`
	LastSeen time.Time         `json:"last_seen,omitzero"`
}

// Store tracks minted and seen tokens; a token minted by another process is admitted on first valid use.
type Store struct {
	signer  Signer
	alive   func(pid int, start string) bool
	now     func() time.Time
	mu      sync.Mutex
	live    map[string]Entry
	revoked map[string]time.Time
	checked map[string]time.Time
}

// NewStore wires a signer; alive checks the token's bound process (proc.Alive), nil skips that check.
func NewStore(signer Signer, alive func(pid int, start string) bool) (*Store, error) {
	if signer == nil {
		return nil, errors.New("session: store needs a signer")
	}
	return &Store{signer: signer, alive: alive, now: time.Now, live: map[string]Entry{}, revoked: map[string]time.Time{},
		checked: map[string]time.Time{}}, nil
}

// Mint signs claims and registers the session; the token is returned once and never kept.
func (s *Store) Mint(claims auth.SessionClaims) (string, Entry, error) {
	token, err := s.signer.Mint(claims)
	if err != nil {
		return "", Entry{}, err
	}
	verified, err := s.signer.Verify(token)
	if err != nil {
		return "", Entry{}, err
	}
	e := entryOf(verified)
	s.mu.Lock()
	s.live[e.Nonce] = e
	s.mu.Unlock()
	return token, e, nil
}

// Validate verifies the signature and expiry, refuses revoked nonces and dead bound processes, and marks it seen.
func (s *Store) Validate(token string) (auth.SessionClaims, error) {
	claims, err := s.signer.Verify(token)
	if err != nil {
		return auth.SessionClaims{}, err
	}
	s.mu.Lock()
	if _, revoked := s.revoked[claims.Nonce]; revoked {
		s.mu.Unlock()
		return auth.SessionClaims{}, ErrRevoked
	}
	now := s.now()
	due := s.alive != nil && claims.PID > 0 && now.Sub(s.checked[claims.Nonce]) >= aliveRecheck
	if !due {
		s.touchLocked(claims, now)
		s.mu.Unlock()
		return claims, nil
	}
	s.mu.Unlock()
	if !s.alive(claims.PID, claims.Start) {
		s.Revoke(claims.Nonce)
		return auth.SessionClaims{}, ErrRevoked
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Re-check revocation after releasing mu for the ps probe so a concurrent Revoke is never undone.
	if _, revoked := s.revoked[claims.Nonce]; revoked {
		return auth.SessionClaims{}, ErrRevoked
	}
	now = s.now()
	s.checked[claims.Nonce] = now
	s.touchLocked(claims, now)
	return claims, nil
}

func (s *Store) touchLocked(claims auth.SessionClaims, now time.Time) {
	e, ok := s.live[claims.Nonce]
	if !ok {
		e = entryOf(claims)
	}
	e.LastSeen = now.UTC()
	s.live[claims.Nonce] = e
}

// Revoke ends a session by nonce; it reports whether the nonce was live.
func (s *Store) Revoke(nonce string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.live[nonce]
	delete(s.live, nonce)
	delete(s.checked, nonce)
	s.revoked[nonce] = s.now()
	return ok
}

// List returns live sessions sorted by nonce, after dropping expired ones.
func (s *Store) List() []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweep()
	out := make([]Entry, 0, len(s.live))
	for _, nonce := range slices.Sorted(maps.Keys(s.live)) {
		out = append(out, s.live[nonce])
	}
	return out
}

// Count is the number of live sessions.
func (s *Store) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweep()
	return len(s.live)
}

// sweep drops expired sessions and revocations older than the nominal token life; callers hold mu.
func (s *Store) sweep() {
	now := s.now()
	for nonce, e := range s.live {
		if !now.Before(e.Expires) {
			delete(s.live, nonce)
			delete(s.checked, nonce)
		}
	}
	for nonce, at := range s.revoked {
		if now.Sub(at) > auth.SessionTTL {
			delete(s.revoked, nonce)
		}
	}
}

func entryOf(c auth.SessionClaims) Entry {
	return Entry{
		Nonce: c.Nonce, Agent: c.Agent, Dispatch: c.Dispatch, Profiles: slices.Clone(c.Profiles), PID: c.PID,
		Minted: time.Unix(c.IssuedAt, 0).UTC(), Expires: time.Unix(c.ExpiresAt, 0).UTC(),
	}
}
