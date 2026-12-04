package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/store/vault"
)

// MintFunc produces a fresh token; the cache runs at most one per login at a time.
type MintFunc func(ctx context.Context) (Token, error)

// Slot says what a cached token is bound to and where it persists.
type Slot struct {
	// Bind ties the token to its inputs (host, client id, secret hash); a different Bind is a miss.
	Bind string
	// SecretName is the sealed vault secret that persists the value; empty keeps the token in memory only.
	SecretName string
}

// Cache holds minted tokens per login in memory and, for slots that name a secret, in the vault.
type Cache struct {
	vault *vault.Store
	skew  time.Duration
	now   func() time.Time

	mu         sync.Mutex
	entries    map[route.LoginID]*cacheEntry
	persistErr error
}

// cacheEntry serialises one login; gate is a 1-slot channel so a waiter can leave on context cancel.
type cacheEntry struct {
	gate  chan struct{}
	set   bool
	bind  string
	token Token
}

// sealedAccess is the vault secret payload of a persisted token.
type sealedAccess struct {
	Access string `json:"access"`
	Bind   string `json:"bind"`
}

// tokenMeta is the cache-bucket document of a persisted token; it never holds the value.
type tokenMeta struct {
	Schema     int            `json:"schema"`
	Login      route.LoginID  `json:"login"`
	Kind       string         `json:"kind"`
	HeaderName string         `json:"header_name,omitempty"`
	ExpiresAt  time.Time      `json:"expires_at,omitzero"`
	Source     string         `json:"source"`
	Identity   string         `json:"identity,omitempty"`
	Exposure   reach.Exposure `json:"exposure,omitempty"`
	Bind       string         `json:"bind"`
	MintedAt   time.Time      `json:"minted_at"`
}

// NewCache builds a token cache; a nil vault keeps every token in memory only.
func NewCache(v *vault.Store, skew time.Duration) *Cache {
	return &Cache{vault: v, skew: skew, now: time.Now, entries: map[route.LoginID]*cacheEntry{}}
}

// Do returns the cached token for login, or runs mint once while concurrent callers for that login wait.
func (c *Cache) Do(ctx context.Context, login route.LoginID, slot Slot, mint MintFunc) (Token, error) {
	entry := c.entry(login)
	select {
	case entry.gate <- struct{}{}:
	case <-ctx.Done():
		return Token{}, ctx.Err()
	}
	defer func() { <-entry.gate }()
	if entry.set && entry.bind == slot.Bind && entry.token.Valid(c.now(), c.skew) {
		return entry.token, nil
	}
	if token, ok := c.load(ctx, login, slot); ok {
		entry.set, entry.bind, entry.token = true, slot.Bind, token
		return token, nil
	}
	token, err := mint(ctx)
	if err != nil {
		return Token{}, err
	}
	entry.set, entry.bind, entry.token = true, slot.Bind, token
	c.notePersist(c.store(ctx, login, slot, token))
	return token, nil
}

// Forget drops a login's token from memory and the vault, so the next Do mints again.
func (c *Cache) Forget(ctx context.Context, login route.LoginID, slot Slot) error {
	entry := c.entry(login)
	select {
	case entry.gate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-entry.gate }()
	entry.set, entry.bind, entry.token = false, "", Token{}
	if c.vault == nil || slot.SecretName == "" {
		return nil
	}
	if err := c.vault.DeleteCache(metaName(login)); err != nil {
		return fmt.Errorf("auth: forget %s: %w", login, err)
	}
	if err := c.vault.DeleteSecret(ctx, slot.SecretName); err != nil {
		return fmt.Errorf("auth: forget %s: %w", login, err)
	}
	return nil
}

// PersistErr returns the last failure to write a minted token to the vault; the token itself was still served.
func (c *Cache) PersistErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.persistErr
}

func (c *Cache) notePersist(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.persistErr = err
}

func (c *Cache) entry(login route.LoginID) *cacheEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[login]
	if !ok {
		entry = &cacheEntry{gate: make(chan struct{}, 1)}
		c.entries[login] = entry
	}
	return entry
}

// load reads a persisted token; any miss, mismatch or unreadable record means mint again.
func (c *Cache) load(ctx context.Context, login route.LoginID, slot Slot) (Token, bool) {
	if c.vault == nil || slot.SecretName == "" {
		return Token{}, false
	}
	token, ok := c.loadMeta(login, slot)
	if !ok {
		return Token{}, false
	}
	sealed, err := c.vault.GetSecret(ctx, slot.SecretName)
	if err != nil {
		return Token{}, false
	}
	var access sealedAccess
	if err := json.Unmarshal([]byte(sealed), &access); err != nil || access.Bind != slot.Bind || access.Access == "" {
		return Token{}, false
	}
	token.Value = access.Access
	return token, true
}

// loadMeta returns the value-free token when its metadata matches the slot and has not expired.
func (c *Cache) loadMeta(login route.LoginID, slot Slot) (Token, bool) {
	raw, ok, err := c.vault.GetCache(metaName(login))
	if err != nil || !ok {
		return Token{}, false
	}
	var meta tokenMeta
	if err := json.Unmarshal(raw, &meta); err != nil || meta.Bind != slot.Bind {
		return Token{}, false
	}
	token := Token{
		Kind: meta.Kind, HeaderName: meta.HeaderName, ExpiresAt: meta.ExpiresAt, Source: meta.Source,
		Identity: meta.Identity, Exposure: meta.Exposure,
	}
	return token, token.Valid(c.now(), c.skew)
}

// store seals the value as a vault secret and writes value-free metadata to the cache bucket.
func (c *Cache) store(ctx context.Context, login route.LoginID, slot Slot, token Token) error {
	if c.vault == nil || slot.SecretName == "" || token.Value == "" {
		return nil
	}
	sealed, err := json.Marshal(sealedAccess{Access: token.Value, Bind: slot.Bind})
	if err != nil {
		return errors.New("auth: encode cached token")
	}
	if err := c.vault.SetSecret(ctx, slot.SecretName, string(sealed)); err != nil {
		return fmt.Errorf("auth: persist token for %s: %w", login, err)
	}
	meta, err := json.Marshal(tokenMeta{
		Schema: 1, Login: login, Kind: token.Kind, HeaderName: token.HeaderName, ExpiresAt: token.ExpiresAt.UTC(),
		Source: token.Source, Identity: token.Identity, Exposure: token.Exposure, Bind: slot.Bind,
		MintedAt: c.now().UTC(),
	})
	if err != nil {
		return fmt.Errorf("auth: encode token metadata for %s: %w", login, err)
	}
	if err := c.vault.SetCache(metaName(login), meta); err != nil {
		return fmt.Errorf("auth: persist token metadata for %s: %w", login, err)
	}
	return nil
}

func metaName(login route.LoginID) string { return "token/" + string(login) }
