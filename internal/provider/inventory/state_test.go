package inventory

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
)

func TestStateStoreAndServedCache(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	store := NewStateStore(filepath.Join(dir, "state.json"))
	if loaded, err := store.Load(); err != nil || len(loaded) != 0 {
		t.Fatalf("Load(missing) = %v, %v; want empty, nil", loaded, err)
	}
	login := route.ProviderOpenAI.Login("acct")
	if err := store.MarkModelCooldown(login, "gpt-5", http.StatusTooManyRequests, "limit", now.Add(time.Minute)); err != nil {
		t.Fatalf("MarkModelCooldown() error = %v", err)
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if ok, _ := IsModelHealthy(loaded[login], "gpt-5", now); ok {
		t.Fatal("IsModelHealthy(now) = true; want false during cooldown")
	}
	if ok, _ := IsModelHealthy(loaded[login], "gpt-5", now.Add(time.Minute)); !ok {
		t.Fatal("IsModelHealthy(at expiry) = false; want true")
	}
	otherRoute := route.ProviderAnthropic.Login("other").Route(route.AgentClaude, "claude-opus-4")
	if err := store.MarkRouteCooldown(login, otherRoute, http.StatusTooManyRequests, "bad", now.Add(time.Minute)); err == nil {
		t.Fatal("MarkRouteCooldown(foreign route) = nil; want error")
	}
	newerPath := filepath.Join(dir, "newer.json")
	if err := os.WriteFile(newerPath, []byte(`{"schema":99,"logins":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStateStore(newerPath).Load(); !errors.Is(err, ErrNewerSchema) {
		t.Fatalf("Load(newer schema) error = %v; want ErrNewerSchema", err)
	}
	cache := NewServedCache(filepath.Join(dir, "served.json"), time.Hour)
	if err := cache.PutHost("k", "https://example.test", []reach.ServedModel{{ID: "gpt-5", Wire: route.WireOpenAI, Ready: true}}, now); err != nil {
		t.Fatalf("PutHost() error = %v", err)
	}
	if models, found, fresh := cache.Get("k", now.Add(30*time.Minute)); !found || !fresh || len(models) != 1 || models[0].ID != "gpt-5" {
		t.Fatalf("Get(fresh) = %v, %v, %v; want [gpt-5], true, true", models, found, fresh)
	}
	if _, found, fresh := cache.Get("k", now.Add(2*time.Hour)); !found || fresh {
		t.Fatalf("Get(stale) = found %v, fresh %v; want true, false", found, fresh)
	}
	if err := cache.Put("", nil, now); err == nil {
		t.Fatal("Put(empty key) = nil; want error")
	}
}
