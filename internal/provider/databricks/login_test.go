package databricks_test

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/provider/databricks"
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
