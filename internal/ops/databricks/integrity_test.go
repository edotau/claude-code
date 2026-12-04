package databricks_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/ops/databricks"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
)

func TestValidateAPIPathAndWorkspaceHost(t *testing.T) {
	if err := databricks.ValidateAPIPath("/api/2.0/serving-endpoints"); err != nil {
		t.Fatalf("ValidateAPIPath(valid) = %v, want nil", err)
	}
	for _, bad := range []string{"", "/other", "https://ws.example.com/api/2.0/clusters", "api/2.0/clusters"} {
		if err := databricks.ValidateAPIPath(bad); err == nil {
			t.Fatalf("ValidateAPIPath(%q) = nil, want error", bad)
		}
	}
	if got := databricks.NormalizeWorkspaceHost(" ws.example.com/api/2.0?x=1 "); got != "https://ws.example.com" {
		t.Fatalf("NormalizeWorkspaceHost(bare) = %q, want https://ws.example.com", got)
	}
	if got := databricks.NormalizeWorkspaceHost("http://localhost:8080/path"); got != "http://localhost:8080" {
		t.Fatalf("NormalizeWorkspaceHost(http) = %q, want http://localhost:8080", got)
	}
	if got := databricks.NormalizeWorkspaceHost("https://"); got != "" {
		t.Fatalf("NormalizeWorkspaceHost(empty host) = %q, want empty", got)
	}
	host := databricks.WorkspaceHost(registry.ProfileSpec{}, auth.DBXSection{Host: "fallback.example.com/path"})
	if host != "https://fallback.example.com" {
		t.Fatalf("WorkspaceHost(fallback) = %q, want https://fallback.example.com", host)
	}
}

func TestProfilesExportAndImportRoundTrip(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "databrickscfg")
	content := strings.Join([]string{
		"[__settings__]", "foo = bar", "",
		"[ws_m2m]", "host = m2m.example.com/extra", "client_id = cid", "client_secret = top-secret-value", "",
		"[ws_pat]", "host = https://pat.example.com", "token = dapi-secret-token", "",
		"[ws_nohost]", "auth_type = databricks-cli", "",
		"[bad/name]", "host = https://bad.example.com", "",
	}, "\n")
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	infos, err := databricks.Profiles(cfgPath)
	if err != nil || len(infos) != 4 {
		t.Fatalf("Profiles() = (%d, %v), want 4 entries", len(infos), err)
	}
	if infos[0].Host != "https://m2m.example.com" || infos[0].Auth != reach.AuthM2M || !infos[0].HasClientSecret {
		t.Fatalf("infos[0] = %+v, want normalized m2m profile", infos[0])
	}
	exported := databricks.ExportConfig(infos)
	if !strings.Contains(exported, "[ws_m2m]") || strings.Contains(exported, "top-secret-value") || strings.Contains(exported, "dapi-secret-token") {
		t.Fatalf("ExportConfig leaked secrets or missed header:\n%s", exported)
	}
	cfg, err := auth.LoadDatabricksConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadDatabricksConfig: %v", err)
	}
	items := databricks.PlanImport(cfg, nil)
	if len(items) != 4 || items[0].Action != databricks.ActionAdd || items[2].Action != databricks.ActionSkip || items[3].Action != databricks.ActionSkip {
		t.Fatalf("PlanImport() = %+v, want add/add/skip/skip", items)
	}
	base := registry.ProviderSpec{ID: route.ProviderDatabricks, Name: "Databricks"}
	merged, err := databricks.MergeImport(nil, base, items)
	if err != nil || !json.Valid(merged) || !strings.Contains(string(merged), "ws_m2m") || strings.Contains(string(merged), "ws_nohost") {
		t.Fatalf("MergeImport() = (%s, %v), want valid overlay with added profiles only", merged, err)
	}
	if _, err := databricks.MergeImport([]byte("{bad"), base, items); err == nil {
		t.Fatal("MergeImport(invalid JSON) = nil, want error")
	}
}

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
