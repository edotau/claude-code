package databricks_test

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/databricks"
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

func TestProfileInfoAuthSummaryAndProfilelessFallback(t *testing.T) {
	t.Setenv("DATABRICKS_CONFIG_FILE", filepath.Join(t.TempDir(), "missing.cfg"))
	unified := databricks.ProfileInfo{Auth: reach.AuthOAuth, HasClientID: true, HasClientSecret: true, HasU2M: true}
	if got := unified.AuthSummary(); got != "m2m+oauth" {
		t.Fatalf("AuthSummary(unified) = %q, want m2m+oauth", got)
	}
	allThree := databricks.ProfileInfo{Auth: reach.AuthOAuth, HasClientID: true, HasClientSecret: true, HasU2M: true, HasToken: true}
	if got := allThree.AuthSummary(); got != "m2m+oauth+pat" {
		t.Fatalf("AuthSummary(allThree) = %q, want m2m+oauth+pat", got)
	}
	srvQA := newU2MAndM2MServer()
	defer srvQA.Close()
	ctx := t.Context()
	store := openTestVault(t)
	_ = store.SetSecret(ctx, "DATABRICKS_QA_M2M", "qa-sp-secret")
	overlay := fmt.Sprintf(`{"schema":1,"providers":{"databricks":{"id":"databricks","profiles":{
		"dev":{"id":"dev","provider":"databricks","endpoint":{"host":"https://dev.example"},"auth":{"kind":"oauth"}},
		"qa":{"id":"qa","provider":"databricks","endpoint":{"host":%q},"auth":{"kind":"oauth","m2m":{"client_id":"sp-qa","client_secret_ref":"@secret:DATABRICKS_QA_M2M"}}}
	}}}}`, srvQA.URL)
	reg, err := registry.Load(nil, []byte(overlay))
	if err != nil {
		t.Fatal(err)
	}
	acq := auth.NewAcquirer(store, srvQA.Client())
	res, err := databricks.ResolveEnv(ctx, reg, acq, "", "")
	if err != nil || res.Profile != "qa" || res.Auth != reach.AuthM2M || res.Env["DATABRICKS_TOKEN"] != "m2m-minted" {
		t.Fatalf("ResolveEnv(profileless) = (%+v, err=%v), want qa m2m fallback", res, err)
	}
	rep, tok, err := databricks.FetchToken(ctx, reg, acq, "", "")
	if err != nil || rep.Profile != "qa" || rep.Auth != reach.AuthM2M || tok != "m2m-minted" {
		t.Fatalf("FetchToken(profileless) = (%+v, len=%d, err=%v), want qa m2m fallback", rep, len(tok), err)
	}
}
