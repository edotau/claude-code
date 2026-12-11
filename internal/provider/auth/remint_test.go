package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/store/vault"
)

func TestTokenDualClockExpiry(t *testing.T) {
	base := time.Now()
	var tok Token
	tok.stampExpiry(base, base.Add(10*time.Minute))
	if !tok.Valid(base.Add(5*time.Minute), time.Minute) {
		t.Fatal("expected token valid at +5m")
	}
	if tok.Valid(base.Add(9*time.Minute+30*time.Second), time.Minute) {
		t.Fatal("expected token invalid within 1m skew")
	}
	// Wall clock rolled backward: monotonic clock must still catch expiry when ttl elapsed.
	tok.ExpiresAt = base.Add(24 * time.Hour)
	if tok.Valid(base.Add(10*time.Minute), time.Minute) {
		t.Fatal("expected monotonic ttl check to expire token despite future wall-clock ExpiresAt")
	}
}

func TestForgetLoginForcesOAuthRefresh(t *testing.T) {
	t.Setenv(vault.EnvKeyVar, strings.Repeat("cd", 32))
	store, _, _, err := vault.Init(context.Background(), vault.Options{Path: filepath.Join(t.TempDir(), "vault.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	var refreshes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshes.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "fresh-access-tok", "refresh_token": "fresh-refresh-tok", "expires_in": 3600,
		})
	}))
	defer srv.Close()

	now := time.Now().UTC()
	sealed := SealedOAuth{Refresh: "old-refresh", Access: "revoked-access", Sealed: now.Add(-time.Minute).UnixNano(), Exp: now.Add(time.Hour).Unix()}
	raw, _ := json.Marshal(sealed)
	if err := store.SetSecret(context.Background(), "DATABRICKS_DEV_OAUTH", string(raw)); err != nil {
		t.Fatal(err)
	}

	prov := registry.ProviderSpec{ID: route.ProviderDatabricks, Auth: reach.AuthOAuth}
	prof := registry.ProfileSpec{ID: "dev", Provider: route.ProviderDatabricks, Auth: reach.AuthOAuth, WorkspaceHost: srv.URL}
	acq := NewAcquirer(store, srv.Client())

	first, err := acq.Acquire(context.Background(), prov, prof)
	if err != nil || first.Value != "revoked-access" {
		t.Fatalf("first Acquire = (%q, %v), want revoked-access", first.Value, err)
	}
	if !acq.Cache().ExpiringWithin(prof.Login(), 2*time.Hour) || acq.Cache().ExpiringWithin(prof.Login(), 5*time.Minute) {
		t.Fatal("ExpiringWithin window mismatch")
	}
	if err := acq.Cache().ForgetLogin(context.Background(), prof.Login()); err != nil {
		t.Fatal(err)
	}
	second, err := acq.Acquire(context.Background(), prov, prof)
	if err != nil || second.Value != "fresh-access-tok" || refreshes.Load() != 1 {
		t.Fatalf("after ForgetLogin: tok=%q err=%v refreshes=%d", second.Value, err, refreshes.Load())
	}
}
