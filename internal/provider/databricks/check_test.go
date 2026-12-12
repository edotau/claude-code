package databricks_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/databricks"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/store/vault"
)

func openTestVault(t *testing.T) *vault.Store {
	t.Helper()
	t.Setenv(vault.EnvKeyVar, strings.Repeat("cd", 32))
	store, _, _, err := vault.Init(context.Background(), vault.Options{Path: filepath.Join(t.TempDir(), "vault.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func newGatewayRefreshTestServer(calls *atomic.Int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oidc/v1/token":
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "fresh-user-oauth", "refresh_token": "fresh-refresh", "expires_in": 3600,
			})
		case "/api/2.0/unity-catalog/model-services", "/api/2.1/unity-catalog/model-services":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_services": []map[string]any{
					{"name": "claude-fable-5-2-pre-efs-zdr", "supported_api_types": []string{"ANTHROPIC_MESSAGES"}},
					{"name": "gpt-6-2-astra", "supported_api_types": []string{"OPENAI_RESPONSES"}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestCheckProfileOneShotOAuthRefreshAndGatewayEndpoints(t *testing.T) {
	var tokenCalls atomic.Int32
	srv := newGatewayRefreshTestServer(&tokenCalls)
	defer srv.Close()

	ctx := context.Background()
	store := openTestVault(t)
	sealed, _ := json.Marshal(auth.SealedOAuth{Refresh: "r1", Access: "expired", Exp: 1})
	if err := store.SetSecret(ctx, "DATABRICKS_QA_OAUTH", string(sealed)); err != nil {
		t.Fatal(err)
	}
	gwProv := registry.ProviderSpec{
		ID: route.ProviderAIGateway, Surface: route.SurfaceGateway, Auth: reach.AuthOAuth,
	}
	gwProf := registry.ProfileSpec{
		ID: "gw-qa", Provider: route.ProviderAIGateway, Surface: route.SurfaceGateway,
		WorkspaceHost: srv.URL, Auth: reach.AuthOAuth,
		AuthSpec: route.AuthSpec{Kind: "oauth", SecretRef: "DATABRICKS_QA_OAUTH"},
	}
	acq := auth.NewAcquirer(store, srv.Client())
	if _, err := acq.AcquireExact(ctx, gwProv, gwProf); err == nil {
		t.Fatal("initial AcquireExact = nil, want invalid_grant error")
	}
	res := databricks.CheckProfile(ctx, gwProv, gwProf, acq, nil)
	if res.UserOAuth.Health != reach.HealthOK || res.Health != reach.HealthOK {
		t.Fatalf("CheckProfile health=%s oauth=%+v, want ok after one-shot refresh", res.Health, res.UserOAuth)
	}
	if res.ReadyEndpoints != 2 || res.TotalEndpoints != 2 {
		t.Fatalf("gateway endpoints = %d/%d, want 2/2", res.ReadyEndpoints, res.TotalEndpoints)
	}
}

func TestCheckProfileOAuthNotMaskedBySPAndEmitsLoginHint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oidc/v1/token":
			_ = r.ParseForm()
			if r.Form.Get("grant_type") == "client_credentials" {
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "sp-tok", "expires_in": 3600})
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
		case "/api/2.0/serving-endpoints":
			_ = json.NewEncoder(w).Encode(map[string]any{"endpoints": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	store := openTestVault(t)
	sealed, _ := json.Marshal(auth.SealedOAuth{Refresh: "lapsed", Access: "expired", Exp: 1})
	_ = store.SetSecret(ctx, "DATABRICKS_QA_OAUTH", string(sealed))
	_ = store.SetSecret(ctx, "DATABRICKS_QA_M2M", "sp-secret")

	prov := registry.ProviderSpec{ID: route.ProviderDatabricks, Surface: route.SurfaceServing, Auth: reach.AuthOAuth}
	prof := registry.ProfileSpec{
		ID: "qa", Provider: route.ProviderDatabricks, Surface: route.SurfaceServing,
		WorkspaceHost: srv.URL, Auth: reach.AuthOAuth, Options: map[string]any{"client_id": "sp-id"},
	}
	res := databricks.CheckProfile(ctx, prov, prof, auth.NewAcquirer(store, srv.Client()), nil)
	if res.SP.Health != reach.HealthOK || res.UserOAuth.Health != reach.HealthNeedsLogin {
		t.Fatalf("SP=%s OAuth=%s, want ok / needs_login", res.SP.Health, res.UserOAuth.Health)
	}
	if table := databricks.FormatCheckTable([]databricks.ProfileCheck{res}); !strings.Contains(table, "sign in: claude-code databricks login --profile qa") {
		t.Fatalf("table missing sign-in hint:\n%s", table)
	}
}
