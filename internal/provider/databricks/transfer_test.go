package databricks_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/databricks"
	"github.com/edotau/claude-code/internal/provider/registry"
)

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
	s := string(merged)
	if !strings.Contains(s, `"endpoint"`) || !strings.Contains(s, `"auth"`) || strings.Contains(s, `"auth_spec"`) || strings.Contains(s, `"workspace_host"`) {
		t.Fatalf("MergeImport() wrote non-canonical overlay keys:\n%s", s)
	}
	if _, err := databricks.MergeImport([]byte("{bad"), base, items); err == nil {
		t.Fatal("MergeImport(invalid JSON) = nil, want error")
	}
}
