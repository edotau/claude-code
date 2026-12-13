package dbx

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/verb"
)

func TestDatabricksEnvRedactsWithoutExportAndUnsetsConflicts(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	vaultPath := filepath.Join(dir, "vault-v1.db")
	t.Setenv("CLAUDE_CODE_VAULT_KEY_FILE", filepath.Join(dir, "vault.key"))
	store, _, _, err := vault.Init(ctx, vault.Options{Path: vaultPath})
	if err != nil {
		t.Fatalf("vault.Init: %v", err)
	}
	const rawSecret = "dapi-super-secret-token-value-12345"
	if err := store.SetOverlay("providers", []byte(`{"schema":1,"providers":{"databricks":{"id":"databricks","profiles":{
		"dev":{"id":"dev","provider":"databricks","workspace_host":"https://dev.example","auth":{"kind":"pat","pat":{"secret_ref":"@secret:DATABRICKS_DEV_PAT"}}}
	}}}}`)); err != nil {
		t.Fatalf("SetOverlay: %v", err)
	}
	if err := store.SetSecret(ctx, "DATABRICKS_DEV_PAT", rawSecret); err != nil {
		t.Fatalf("SetSecret: %v", err)
	}
	_ = store.Close()
	gateway.ResetOverlayCache()

	var out, errBuf bytes.Buffer
	code := runDbxEnv(ctx, []string{"-p", "dev", "--vault", vaultPath}, verb.IO{Out: &out, Err: &errBuf})
	if code != verb.ExitOK {
		t.Fatalf("runDbxEnv exit=%d stderr=%s", code, errBuf.String())
	}
	got := out.String()
	if strings.Contains(got, rawSecret) {
		t.Fatalf("runDbxEnv leaked raw secret without --export:\n%s", got)
	}
	if !strings.Contains(got, "unset DATABRICKS_CONFIG_PROFILE") ||
		!strings.Contains(got, "export DATABRICKS_HOST='https://dev.example'") ||
		!strings.Contains(got, "export DATABRICKS_CLI_DISABLE_TELEMETRY='1'") {
		t.Fatalf("runDbxEnv missing expected exports/unsets:\n%s", got)
	}

	out.Reset()
	errBuf.Reset()
	code = runDbxEnv(ctx, []string{"-p", "dev", "--export", "--vault", vaultPath}, verb.IO{Out: &out, Err: &errBuf})
	if code != verb.ExitOK || !strings.Contains(out.String(), "export DATABRICKS_TOKEN='"+rawSecret+"'") {
		t.Fatalf("runDbxEnv --export = (code=%d, out=%q, err=%q)", code, out.String(), errBuf.String())
	}
}
