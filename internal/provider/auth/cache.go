package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/platform/textx"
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
	// LoginHold is how long the source rests after a failure only a new sign-in can fix; zero uses the usual backoff.
	LoginHold time.Duration
}

// Cache holds minted tokens per login in memory and, for slots that name a secret, in the vault.
type Cache struct {
	open  Opener
	vault *handle // one call's access; nil on a shared cache, so each public call takes its own
	skew  time.Duration
	now   func() time.Time
	state *cacheState
}

// cacheState is shared by every vault-rebound copy of a Cache, so what one call learns serves the next.
type cacheState struct {
	mu         sync.Mutex
	entries    map[route.LoginID]*cacheEntry
	persistErr error
}

// cacheEntry serialises one login; gate is a 1-slot channel so a waiter can leave on context cancel.
type cacheEntry struct {
	gate     chan struct{}
	set      bool
	bind     string
	token    Token
	forgotAt int64              // UnixNano of last Forget/ForgetLogin; forces OAuth refresh past sealed.Exp
	fails    map[string]failure // by Slot.Bind: oauth and m2m share a login but back off apart
}

type forceRefreshKey struct{}

func withForceRefresh(ctx context.Context, since int64) context.Context {
	return context.WithValue(ctx, forceRefreshKey{}, since)
}

func forceRefreshSince(ctx context.Context) int64 {
	v, _ := ctx.Value(forceRefreshKey{}).(int64)
	return v
}

// failure is a remembered mint error; the source is not run again before retryAt.
type failure struct {
	err     error
	count   int
	retryAt time.Time
}

// Mint backoff: 5s doubling per consecutive failure, capped at 2 minutes, plus up to 20% jitter.
const (
	backoffStart = 5 * time.Second
	backoffCap   = 2 * time.Minute
)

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
	state := &cacheState{entries: map[route.LoginID]*cacheEntry{}}
	return &Cache{open: fixedOpener(v), skew: skew, now: time.Now, state: state}
}

// opening returns a shared copy that opens the vault through open and shares this cache's tokens and failures.
func (c *Cache) opening(open Opener) *Cache {
	return &Cache{open: open, skew: c.skew, now: c.now, state: c.state}
}

// bound returns a copy that uses the caller's vault handle, so an Acquirer's reads and the cache's share one open.
func (c *Cache) bound(h *handle) *Cache {
	next := *c
	next.vault = h
	return &next
}

// call returns c with a vault handle: the bound one, else a fresh one that done closes.
func (c *Cache) call() (*Cache, func()) {
	if c.vault != nil {
		return c, func() {}
	}
	next := *c
	next.vault = &handle{open: c.open}
	return &next, next.vault.drop
}

// Do returns the cached token for login, or runs mint once while concurrent callers for that login wait.
// The vault is open only to read before mint and to write after it, so another login is never held up by this one.
func (c *Cache) Do(ctx context.Context, login route.LoginID, slot Slot, mint MintFunc) (Token, error) {
	c, done := c.call()
	defer done()
	entry := c.entry(login)
	if err := entry.lock(ctx, c.vault.drop); err != nil {
		return Token{}, err
	}
	defer entry.unlock()
	if entry.set && entry.bind == slot.Bind && entry.token.Valid(c.now(), c.skew) {
		return entry.token, nil
	}
	v, err := c.vault.get(ctx, false)
	if err != nil {
		return Token{}, fmt.Errorf("auth: %s: %w", login, err)
	}
	if token, ok := c.load(ctx, v, login, slot); ok {
		entry.set, entry.bind, entry.token, entry.forgotAt = true, slot.Bind, token, 0
		return token, nil
	}
	now := c.now()
	if f, ok := c.remembered(v, entry, login, slot.Bind); ok && now.Before(f.retryAt) {
		return Token{}, fmt.Errorf("%w (cooling down after %d failures, retry in %s)",
			f.err, f.count, f.retryAt.Sub(now).Round(time.Second))
	}
	c.vault.drop() // the source runs with the vault closed, so other logins read and write meanwhile
	mintCtx := ctx
	if entry.forgotAt > 0 {
		mintCtx = withForceRefresh(ctx, entry.forgotAt)
	}
	token, err := mint(mintCtx)
	return c.settle(ctx, entry, login, slot, token, err)
}

// settle records a mint's outcome under one read-write open; a vault that will not open costs persistence only.
func (c *Cache) settle(
	ctx context.Context, entry *cacheEntry, login route.LoginID, slot Slot, token Token, err error,
) (Token, error) {
	if err != nil && ctx.Err() != nil {
		return Token{}, err // a cancelled caller says nothing about the source
	}
	hadFail := len(entry.fails) > 0
	if err == nil && slot.SecretName == "" && !hadFail {
		slog.Info("auth: credential source ran", "login", login, "bind", bindLabel(slot.Bind))
		entry.set, entry.bind, entry.token, entry.forgotAt = true, slot.Bind, token, 0
		return token, nil
	}
	wctx := context.WithoutCancel(ctx) // the source already ran: its result is recorded even if the caller has left
	v, verr := c.vault.get(wctx, true)
	if verr != nil {
		verr = fmt.Errorf("auth: record %s: %w", login, verr)
	}
	if err != nil {
		if errors.Is(err, ErrNoCredential) && errors.Is(err, ErrNeedsLogin) {
			c.clearFail(v, entry, login, slot.Bind) // no sign-in is stored: no source ran, so nothing failed or cools down
		} else {
			f := entry.fail(login, slot, err, c.now()) // from the failure, not the start: a slow mint must still wait
			c.storeFail(v, login, slot.Bind, f)
		}
		if verr != nil {
			c.notePersist(verr)
		}
		return Token{}, err
	}
	slog.Info("auth: credential source ran", "login", login, "bind", bindLabel(slot.Bind))
	c.clearFail(v, entry, login, slot.Bind)
	entry.set, entry.bind, entry.token, entry.forgotAt = true, slot.Bind, token, 0
	c.notePersist(errors.Join(verr, c.persist(wctx, v, login, slot, token)))
	return token, nil
}

// lock takes the login's gate; before blocking it runs wait, so a waiter holds no vault open that the holder needs.
func (e *cacheEntry) lock(ctx context.Context, wait func()) error {
	select {
	case e.gate <- struct{}{}:
		return nil
	default:
	}
	wait()
	select {
	case e.gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *cacheEntry) unlock() { <-e.gate }

// Forget drops a login's token from memory and the vault, so the next Do mints again.
func (c *Cache) Forget(ctx context.Context, login route.LoginID, slot Slot) error {
	return c.drop(ctx, login, true, func(v *vault.Store) error {
		if slot.SecretName == "" {
			return nil
		}
		if err := v.DeleteCache(metaName(login)); err != nil && !errors.Is(err, vault.ErrNotFound) {
			return err
		}
		if err := v.DeleteSecret(ctx, slot.SecretName); err != nil && !errors.Is(err, vault.ErrNotFound) {
			return err
		}
		return nil
	})
}

// drop clears a login's token in memory and through persisted, both under the login's gate so no Do reloads between.
// A wired vault that will not open is an error, after the memory copy is already gone.
func (c *Cache) drop(
	ctx context.Context, login route.LoginID, clearFails bool, persisted func(*vault.Store) error,
) error {
	c, done := c.call()
	defer done()
	entry := c.entry(login)
	if err := entry.lock(ctx, c.vault.drop); err != nil {
		return err
	}
	defer entry.unlock()
	entry.set, entry.bind, entry.token, entry.forgotAt = false, "", Token{}, c.now().UnixNano()
	if clearFails {
		entry.fails = nil
	}
	v, err := c.vault.get(ctx, true)
	if err != nil {
		return fmt.Errorf("auth: forget %s: %w", login, err)
	}
	if v == nil {
		return nil
	}
	if clearFails {
		c.saveFails(v, failMeta{Login: login})
	}
	if err := persisted(v); err != nil {
		return fmt.Errorf("auth: forget %s: %w", login, err)
	}
	return nil
}

// ExpiringWithin reports whether login has an in-memory cached token expiring within window; never blocks a live call.
func (c *Cache) ExpiringWithin(login route.LoginID, window time.Duration) bool {
	c.state.mu.Lock()
	entry := c.state.entries[login]
	c.state.mu.Unlock()
	if entry == nil {
		return false
	}
	select {
	case entry.gate <- struct{}{}:
		defer entry.unlock()
	default:
		return false // already refreshing on another goroutine
	}
	return entry.set && !entry.token.ExpiresAt.IsZero() && !entry.token.Valid(c.now(), window)
}

// ForgetLogin drops a rejected token and its metadata; a backoff stays, as Remint also follows failed acquires.
func (c *Cache) ForgetLogin(ctx context.Context, login route.LoginID) error {
	return c.drop(ctx, login, false, func(v *vault.Store) error {
		// The sealed value stays until the next mint overwrites it; without metadata load misses.
		if err := v.DeleteCache(metaName(login)); err != nil && !errors.Is(err, vault.ErrNotFound) {
			return err
		}
		return nil
	})
}

// fail remembers err for the slot's bind and schedules the next allowed run.
func (e *cacheEntry) fail(login route.LoginID, slot Slot, err error, now time.Time) failure {
	if e.fails == nil {
		e.fails = map[string]failure{}
	}
	bind := slot.Bind
	count := e.fails[bind].count + 1
	if slot.LoginHold > 0 && errors.Is(err, ErrNeedsLogin) { // retrying cannot help; a sign-in clears the hold at once
		e.fails[bind] = failure{err: err, count: count, retryAt: now.Add(slot.LoginHold)}
		slog.Info("auth: sign-in needed, source rests until one is stored", "login", login, "bind", bindLabel(bind),
			"rest", slot.LoginHold, "error", failText(err))
		return e.fails[bind]
	}
	wait := backoffStart << min(count-1, 5)
	wait = min(wait, backoffCap)
	wait += rand.N(wait/5 + 1)
	e.fails[bind] = failure{err: err, count: count, retryAt: now.Add(wait)}
	slog.Warn("auth: credential source failed, cooling down", "login", login, "bind", bindLabel(bind),
		"failures", count, "retry_in", wait.Round(time.Second), "error", failText(err))
	return e.fails[bind]
}

// failMeta is the cache-bucket document of a login's remembered failures, by bind label; it never holds a credential.
type failMeta struct {
	Schema int                `json:"schema"`
	Login  route.LoginID      `json:"login"`
	Binds  map[string]failRow `json:"binds"`
}

// failRow is one source's backoff; Error is scrubbed, one line, at most 200 runes.
type failRow struct {
	Count   int       `json:"count"`
	RetryAt time.Time `json:"retry_at"`
	Error   string    `json:"error"`
}

func failName(login route.LoginID) string { return "failure/" + string(login) }

// loadFails reads the login's failure document; a missing or unreadable one is empty.
func (c *Cache) loadFails(v *vault.Store, login route.LoginID) failMeta {
	meta := failMeta{Schema: 1, Login: login}
	if raw, ok, err := v.GetCache(failName(login)); err == nil && ok {
		_ = json.Unmarshal(raw, &meta)
	}
	if meta.Binds == nil {
		meta.Binds = map[string]failRow{}
	}
	return meta
}

// saveFails writes the document, or removes it once no bind is left.
func (c *Cache) saveFails(v *vault.Store, meta failMeta) {
	var err error
	if len(meta.Binds) == 0 {
		if err = v.DeleteCache(failName(meta.Login)); errors.Is(err, vault.ErrNotFound) {
			err = nil
		}
	} else if raw, encErr := json.Marshal(meta); encErr == nil {
		err = v.SetCache(failName(meta.Login), raw)
	}
	if err != nil {
		c.notePersist(fmt.Errorf("auth: persist failure backoff for %s: %w", meta.Login, err))
	}
}

// remembered answers the bind's failure; with a vault its row decides, so another process's failure or sign-in shows.
func (c *Cache) remembered(v *vault.Store, entry *cacheEntry, login route.LoginID, bind string) (failure, bool) {
	f, ok := entry.fails[bind]
	if v == nil {
		return f, ok
	}
	row, found := c.loadFails(v, login).Binds[bindLabel(bind)]
	if !found {
		delete(entry.fails, bind) // cleared elsewhere: a success, or a sign-in's Forget
		return failure{}, false
	}
	if ok && f.retryAt.Equal(row.RetryAt) {
		return f, true // this process's own failure: keep its wrapped error
	}
	f = failure{err: errors.New(row.Error), count: row.Count, retryAt: row.RetryAt}
	if entry.fails == nil {
		entry.fails = map[string]failure{}
	}
	entry.fails[bind] = f
	return f, true
}

// failText is the error as it may be logged and stored: scrubbed, one line, at most 200 runes.
func failText(err error) string {
	return textx.Truncate(strings.Join(strings.Fields(redact.NewScrubber().String(err.Error())), " "), 200)
}

// storeFail writes the failure beside the token metadata so a process started later waits out the same backoff.
func (c *Cache) storeFail(v *vault.Store, login route.LoginID, bind string, f failure) {
	if v == nil {
		return
	}
	meta := c.loadFails(v, login)
	meta.Binds[bindLabel(bind)] = failRow{Count: f.count, RetryAt: f.retryAt.UTC(), Error: failText(f.err)}
	c.saveFails(v, meta)
}

// clearFail forgets the bind's failure in memory and in the vault after a success.
func (c *Cache) clearFail(v *vault.Store, entry *cacheEntry, login route.LoginID, bind string) {
	delete(entry.fails, bind)
	if v == nil {
		return
	}
	meta := c.loadFails(v, login)
	if _, ok := meta.Binds[bindLabel(bind)]; ok {
		delete(meta.Binds, bindLabel(bind))
		c.saveFails(v, meta)
	}
}

// bindLabel keeps hashed binds (m2m inputs) out of logs; named binds are shown as they are.
func bindLabel(bind string) string {
	if len(bind) == 64 && strings.Trim(bind, "0123456789abcdef") == "" {
		return "m2m"
	}
	return bind
}

// PersistErr returns the last failure to write a minted token to the vault; the token itself was still served.
func (c *Cache) PersistErr() error {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	return c.state.persistErr
}

func (c *Cache) notePersist(err error) {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	c.state.persistErr = err
}

func (c *Cache) entry(login route.LoginID) *cacheEntry {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	entry, ok := c.state.entries[login]
	if !ok {
		entry = &cacheEntry{gate: make(chan struct{}, 1)}
		c.state.entries[login] = entry
	}
	return entry
}

// load reads a persisted token; any miss, mismatch or unreadable record means mint again.
func (c *Cache) load(ctx context.Context, v *vault.Store, login route.LoginID, slot Slot) (Token, bool) {
	if v == nil || slot.SecretName == "" {
		return Token{}, false
	}
	token, ok := c.loadMeta(v, login, slot)
	if !ok {
		return Token{}, false
	}
	sealed, err := v.GetSecret(ctx, slot.SecretName)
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
func (c *Cache) loadMeta(v *vault.Store, login route.LoginID, slot Slot) (Token, bool) {
	raw, ok, err := v.GetCache(metaName(login))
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

// persist seals the value as a vault secret and writes value-free metadata to the cache bucket.
func (c *Cache) persist(ctx context.Context, v *vault.Store, login route.LoginID, slot Slot, token Token) error {
	if v == nil || slot.SecretName == "" || token.Value == "" {
		return nil
	}
	sealed, err := json.Marshal(sealedAccess{Access: token.Value, Bind: slot.Bind})
	if err != nil {
		return errors.New("auth: encode cached token")
	}
	if err := v.SetSecret(ctx, slot.SecretName, string(sealed)); err != nil {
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
	if err := v.SetCache(metaName(login), meta); err != nil {
		return fmt.Errorf("auth: persist token metadata for %s: %w", login, err)
	}
	return nil
}

func metaName(login route.LoginID) string { return "token/" + string(login) }
