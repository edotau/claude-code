package inventory

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
)

func TestBuildAndNearestModels(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	okLogin := route.ProviderDatabricks.Login("acct")
	badLogin := route.ProviderAnthropic.Login("old")
	logins := map[route.LoginID]reach.LoginState{
		okLogin:  {Login: okLogin, Provider: route.ProviderDatabricks, Profile: "acct", Health: reach.HealthOK},
		badLogin: {Login: badLogin, Provider: route.ProviderAnthropic, Profile: "old", Health: reach.HealthExpired},
	}
	served := map[route.LoginID][]reach.ServedModel{
		okLogin: {
			{ID: "claude-sonnet-4", Wire: route.WireAnthropic, Ready: true},
			{ID: "claude-haiku-4", Wire: route.WireAnthropic, State: "PENDING"},
		},
	}
	cells := []CellSpec{
		{
			Agent: route.AgentClaude, Provider: route.ProviderDatabricks, Profile: "acct",
			Wire: route.WireAnthropic, Runner: route.RunnerCLI, Direct: true, RequireServed: true,
			Models: []route.ModelID{"claude-sonnet-4", "claude-haiku-4", "missing-model"},
		},
		{
			Agent: route.AgentClaude, Provider: route.ProviderAnthropic, Profile: "old",
			Wire: route.WireAnthropic, Runner: route.RunnerCLI, Models: []route.ModelID{"claude-opus-4"},
		},
		{Agent: "", Provider: route.ProviderOpenAI, Profile: "acct", Wire: route.WireOpenAI, Runner: route.RunnerCLI},
	}
	inv := Build(now, logins, served, cells)
	if inv.Schema != 1 || len(inv.Entries) != 1 || len(inv.Unavailable) != 4 {
		t.Fatalf("Build() = schema %d, %d entries, %d unavailable; want 1, 1, 4", inv.Schema, len(inv.Entries), len(inv.Unavailable))
	}
	entry := inv.Entries[0]
	if entry.Model != "claude-sonnet-4" || !entry.Verified || entry.Exposure != reach.ExposureRealCredential {
		t.Fatalf("entry = %+v; want verified direct claude-sonnet-4", entry)
	}
	if got := NearestModels(inv, "sonnet", 2); !slices.Equal(got, []route.ModelID{"claude-sonnet-4"}) {
		t.Fatalf("NearestModels(sonnet) = %v; want [claude-sonnet-4]", got)
	}
	if got := NearestModels(inv, "", 2); len(got) != 0 {
		t.Fatalf("NearestModels(empty) = %v; want empty", got)
	}
}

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

func TestErrorsAndFetchDatabricksServing(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if got := ClassifyHTTP(http.StatusUnauthorized, nil, ""); got != status.ErrAuth {
		t.Fatalf("ClassifyHTTP(401) = %q; want %q", got, status.ErrAuth)
	}
	if got := ClassifyHTTP(http.StatusBadRequest, []byte("context_length_exceeded"), ""); got != status.ErrContext {
		t.Fatalf("ClassifyHTTP(400 context) = %q; want %q", got, status.ErrContext)
	}
	if got := ClassifyHTTP(http.StatusServiceUnavailable, nil, "10"); got != status.ErrRateLimit {
		t.Fatalf("ClassifyHTTP(503 retry) = %q; want %q", got, status.ErrRateLimit)
	}
	if got := ClassifyHTTP(http.StatusServiceUnavailable, nil, ""); got != ErrUpstream {
		t.Fatalf("ClassifyHTTP(503 plain) = %q; want %q", got, ErrUpstream)
	}
	if got := ClassifyTransport(context.Canceled); got != status.ErrCanceled {
		t.Fatalf("ClassifyTransport(canceled) = %q; want %q", got, status.ErrCanceled)
	}
	if got := ParseRetryAfter("12", now); got != 12*time.Second {
		t.Fatalf("ParseRetryAfter(12) = %v; want 12s", got)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"endpoints":[{"name":"databricks-claude-sonnet-4","task":"llm/v1/chat","state":{"ready":"READY"}},{"name":"bge-embed","task":"llm/v1/embeddings","state":{"ready":"READY"}}]}`))
	}))
	defer srv.Close()
	models, err := FetchDatabricksServing(context.Background(), srv.Client(), srv.URL, "tok")
	if err != nil {
		t.Fatalf("FetchDatabricksServing() error = %v", err)
	}
	if len(models) != 1 || models[0].ID != "databricks-claude-sonnet-4" || models[0].Wire != route.WireAnthropic || !models[0].Ready {
		t.Fatalf("models = %+v; want 1 ready anthropic claude model", models)
	}
	if _, err := FetchDatabricksServing(context.Background(), srv.Client(), "", ""); err == nil {
		t.Fatal("FetchDatabricksServing(empty host) = nil; want error")
	}
}
