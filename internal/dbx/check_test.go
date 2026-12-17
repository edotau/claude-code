package dbx

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/edotau/claude-code/internal/gateway"
	provdbx "github.com/edotau/claude-code/internal/provider/databricks"
	"github.com/edotau/claude-code/internal/store/reachdb"
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/verb"
)

func initTestCheckVault(t *testing.T, dir string) string {
	t.Helper()
	vaultPath := filepath.Join(dir, "state", "vault-v1.db")
	if err := os.MkdirAll(filepath.Dir(vaultPath), 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	t.Setenv("HOME", dir)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("CLAUDE_CODE_VAULT_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	store, _, _, err := vault.Init(context.Background(), vault.Options{Path: vaultPath})
	if err != nil {
		t.Fatalf("vault.Init: %v", err)
	}
	_ = store.Close()
	gateway.ResetOverlayCache()
	gateway.ResetReachCache()
	return vaultPath
}

func seedLegacyVaultForAutoImport(t *testing.T, ctx context.Context, vaultPath string) {
	t.Helper()
	store, err := gateway.OpenVaultStore(ctx, vaultPath)
	if err != nil {
		t.Fatalf("OpenVaultStore: %v", err)
	}
	legacyOverlay := `{"schema":1,"providers":{
		"databricks":{"id":"databricks","profiles":{
			"digitalbtd-dev":{"id":"digitalbtd-dev","provider":"databricks","workspace_host":"https://dev.example"}
		}},
		"ai-gateway":{"id":"ai-gateway","profiles":{
			"gw-dev":{"id":"gw-dev","provider":"ai-gateway","workspace_host":"https://dev.example"}
		}}
	}}`
	if err := store.SetOverlay("providers", []byte(legacyOverlay)); err != nil {
		t.Fatalf("SetOverlay: %v", err)
	}
	if err := store.SetSecret(ctx, "AI_GATEWAY_GW_DEV_OAUTH", "dup-secret"); err != nil {
		t.Fatalf("SetSecret: %v", err)
	}
	_ = store.Close()
	gateway.ResetOverlayCache()
}

func TestMaybeAutoImportDbxIdempotentAndScrubbedConfig(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	vaultPath := initTestCheckVault(t, dir)
	seedLegacyVaultForAutoImport(t, ctx, vaultPath)

	cfgPath := filepath.Join(dir, "databrickscfg")
	cfgText := "[digitalbtd-dev]\nhost = https://dev.example\nauth_type = databricks-cli\n\n" +
		"[dev]\nhost = https://dev.example\nclient_id = sp-123\nclient_secret = sp-secret-xyz\n"
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	env, err := OpenEnv(ctx, vaultPath, true)
	if err != nil {
		t.Fatalf("OpenEnv(1): %v", err)
	}
	rep, imported, err := maybeAutoImportDbx(ctx, &env, cfgPath, vaultPath)
	env.Close()
	if err != nil || !imported || len(rep.Workspaces) != 1 || rep.Workspaces[0].Profile != "dev" {
		t.Fatalf("first maybeAutoImportDbx = (imported=%v, rep=%+v, err=%v), want imported dev", imported, rep, err)
	}
	if len(rep.PurgedProfiles) == 0 || len(rep.PurgedSecrets) == 0 {
		t.Fatalf("expected legacy profiles and secrets purged, got %+v", rep)
	}

	env2, err := OpenEnv(ctx, vaultPath, true)
	if err != nil {
		t.Fatalf("OpenEnv(2): %v", err)
	}
	defer env2.Close()
	if _, imported2, err := maybeAutoImportDbx(ctx, &env2, cfgPath, vaultPath); err != nil || imported2 {
		t.Fatalf("second maybeAutoImportDbx = (imported=%v, err=%v), want idempotent no-op", imported2, err)
	}
	_ = env2.Store.DeleteSecret(ctx, "DATABRICKS_DEV_M2M")
	scrubbedPath := filepath.Join(dir, "scrubbed.cfg")
	_ = os.WriteFile(scrubbedPath, []byte("[dev]\nhost = https://dev.example\nclient_id = sp-123\n"), 0o600)
	if _, imported3, err := maybeAutoImportDbx(ctx, &env2, scrubbedPath, vaultPath); err != nil || imported3 {
		t.Fatalf("scrubbed config maybeAutoImportDbx = (imported=%v, err=%v), want false", imported3, err)
	}
}

func newUmbrellaStubServer(t *testing.T, dir string, probeCalls *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oidc/v1/token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "sp-tok-123", "token_type": "Bearer", "expires_in": 3600,
			})
		case "/api/2.0/serving-endpoints":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"endpoints": []map[string]any{{
					"name": "databricks-claude-sonnet-5-5", "task": "llm/v1/chat",
					"state": map[string]string{"ready": "READY"},
				}},
			})
		case "/api/2.0/unity-catalog/model-services", "/api/2.1/unity-catalog/model-services":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_services": []map[string]any{{
					"name": "claude-sonnet-5-5", "supported_api_types": []string{"ANTHROPIC_MESSAGES"},
				}},
			})
		case "/serving-endpoints/anthropic/v1/messages", "/ai-gateway/anthropic/v1/messages":
			probeCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "msg_1", "type": "message", "role": "assistant",
				"content": []map[string]string{{"type": "text", "text": "ok"}}, "stop_reason": "end_turn"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	certsDir := filepath.Join(dir, "state", "certs")
	if err := os.MkdirAll(certsDir, 0o700); err != nil {
		t.Fatalf("MkdirAll certs: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(filepath.Join(certsDir, "corp-ca-bundle.pem"), pemBytes, 0o600); err != nil {
		t.Fatalf("WriteFile CA bundle: %v", err)
	}
	return srv
}

func assertVerifiedReachCount(t *testing.T, ctx context.Context, dir string, want int) {
	t.Helper()
	db, err := reachdb.OpenReadOnly(ctx, filepath.Join(dir, "state", "providers", "reach.db"))
	if err != nil {
		t.Fatalf("reachdb.OpenReadOnly: %v", err)
	}
	verified, err := db.Verified(ctx)
	_ = db.Close()
	if err != nil || len(verified) != want {
		t.Fatalf("reach.db verified rows = (%d, %v), want %d", len(verified), err, want)
	}
}

func TestRunDbxCheckEndToEndUmbrella(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	vaultPath := initTestCheckVault(t, dir)
	var probes atomic.Int32
	srv := newUmbrellaStubServer(t, dir, &probes)

	cfgPath := filepath.Join(dir, "databrickscfg")
	cfgText := fmt.Sprintf("[dev]\nhost = %s\nclient_id = sp-dev\nclient_secret = sp-secret\n", srv.URL)
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o600); err != nil {
		t.Fatalf("WriteFile cfg: %v", err)
	}

	var out, errBuf bytes.Buffer
	code := runDbxCheck(ctx, []string{"--config", cfgPath, "--vault", vaultPath}, verb.IO{Out: &out, Err: &errBuf})
	if code != verb.ExitOK || probes.Load() != 2 {
		t.Fatalf("first runDbxCheck exit=%d probes=%d (want 2)\nout=%s\nerr=%s", code, probes.Load(), out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "imported 1 workspace profile(s)") || !strings.Contains(out.String(), "called=2") {
		t.Fatalf("first runDbxCheck output missing import or discovery summary:\n%s", out.String())
	}
	assertVerifiedReachCount(t, ctx, dir, 2)

	out.Reset()
	errBuf.Reset()
	code = runDbxCheck(ctx, []string{"--config", cfgPath, "--vault", vaultPath}, verb.IO{Out: &out, Err: &errBuf})
	if code != verb.ExitOK || probes.Load() != 2 {
		t.Fatalf("second runDbxCheck exit=%d totalProbes=%d (want still 2) err=%s", code, probes.Load(), errBuf.String())
	}
	if strings.Contains(out.String(), "imported ") || !strings.Contains(out.String(), "verified cells fresh") {
		t.Fatalf("second runDbxCheck output should skip import and report fresh cells:\n%s", out.String())
	}

	out.Reset()
	code = runDbxCheck(ctx, []string{"--config", cfgPath, "--vault", vaultPath, "--format", "json"}, verb.IO{Out: &out, Err: &errBuf})
	var report provdbx.CheckReport
	if code != verb.ExitOK || json.Unmarshal(out.Bytes(), &report) != nil || len(report.Profiles) != 1 {
		t.Fatalf("runDbxCheck --format json = (code=%d, body=%q)", code, out.String())
	}
}
