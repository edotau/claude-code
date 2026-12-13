package databricks_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/databricks"
	"github.com/edotau/claude-code/internal/provider/registry"
)

func TestFormatReportsAndResolveErrors(t *testing.T) {
	t.Setenv("DATABRICKS_CONFIG_FILE", filepath.Join(t.TempDir(), "missing.cfg"))
	if _, _, err := databricks.ResolveProfile(nil, ""); err == nil {
		t.Fatal("ResolveProfile(empty, no profiles) = nil, want error")
	}
	if _, err := databricks.Login(t.Context(), nil, nil, databricks.LoginOpts{}); err == nil {
		t.Fatal("Login(nil acquirer) = nil, want error")
	}
	checkJSON, err := databricks.FormatCheckJSON(nil)
	if err != nil {
		t.Fatalf("FormatCheckJSON: %v", err)
	}
	var report databricks.CheckReport
	if err := json.Unmarshal(checkJSON, &report); err != nil || report.Schema != databricks.CheckSchemaVersion || report.Profiles == nil {
		t.Fatalf("CheckReport round-trip = (%+v, %v), want schema %d and non-nil slice", report, err, databricks.CheckSchemaVersion)
	}
	loginJSON, err := databricks.FormatLoginJSON(databricks.LoginResult{Profile: "ws", Host: "https://ws.example.com"})
	if err != nil {
		t.Fatalf("FormatLoginJSON: %v", err)
	}
	var loginRes databricks.LoginResult
	if err := json.Unmarshal(loginJSON, &loginRes); err != nil || loginRes.Schema != databricks.LoginSchemaVersion {
		t.Fatalf("LoginResult round-trip = (%+v, %v), want schema %d", loginRes, err, databricks.LoginSchemaVersion)
	}
}

func newU2MAndM2MServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oidc/v1/token" {
			http.NotFound(w, r)
			return
		}
		_ = r.ParseForm()
		switch r.Form.Get("grant_type") {
		case "refresh_token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "u2m-refreshed", "refresh_token": "r2", "expires_in": 3600,
			})
		case "client_credentials":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "m2m-minted", "expires_in": 3600,
			})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
}

func TestLoginAllOneShotU2MPlusM2MAndSingleProfile(t *testing.T) {
	t.Setenv("DATABRICKS_CONFIG_FILE", filepath.Join(t.TempDir(), "missing.cfg"))
	srvDev := newU2MAndM2MServer()
	defer srvDev.Close()
	srvQA := newU2MAndM2MServer()
	defer srvQA.Close()

	ctx := t.Context()
	store := openTestVault(t)
	sealed, _ := json.Marshal(auth.SealedOAuth{Refresh: "r1", Access: "expired", Exp: 1})
	_ = store.SetSecret(ctx, "DATABRICKS_DEV_OAUTH", string(sealed))
	_ = store.SetSecret(ctx, "DATABRICKS_DEV_M2M", "dev-sp-secret")
	_ = store.SetSecret(ctx, "DATABRICKS_QA_OAUTH", string(sealed))

	overlay := fmt.Sprintf(`{"schema":1,"providers":{"databricks":{"id":"databricks","profiles":{
		"dev":{"id":"dev","provider":"databricks","endpoint":{"host":%q},"auth":{"kind":"oauth","client_id_ref":"DATABRICKS_DEV_CID"}},
		"qa":{"id":"qa","provider":"databricks","endpoint":{"host":%q},"auth":{"kind":"oauth"}}
	}}}}`, srvDev.URL, srvQA.URL)
	_ = store.SetSecret(ctx, "DATABRICKS_DEV_CID", "sp-dev")
	reg, err := registry.Load(nil, []byte(overlay))
	if err != nil {
		t.Fatal(err)
	}
	acq := auth.NewAcquirer(store, srvDev.Client())

	// An explicit user login refreshes U2M alongside the configured M2M principal.
	one, err := databricks.Login(ctx, reg, acq, databricks.LoginOpts{Profile: "dev", User: true})
	if err != nil {
		t.Fatalf("Login(--profile dev): %v", err)
	}
	if one.Profile != "dev" || one.M2MStatus != "ok" || one.M2MProfile != "dev" {
		t.Fatalf("Login(--profile dev) = %+v, want dev with M2MStatus=ok", one)
	}

	// Bare LoginAll uses M2M on dev and U2M on qa, where no M2M principal is configured.
	all, err := databricks.LoginAll(ctx, reg, acq, databricks.LoginOpts{})
	if err != nil || len(all) != 2 {
		t.Fatalf("LoginAll() = (%d, %v), want 2 workspaces", len(all), err)
	}
	if all[0].M2MStatus != "ok" || all[1].M2MStatus != "" {
		t.Fatalf("LoginAll M2M statuses = (%q, %q), want (ok, empty)", all[0].M2MStatus, all[1].M2MStatus)
	}
}
