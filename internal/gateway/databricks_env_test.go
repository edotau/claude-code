package gateway

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/provider/routing/pick"
	"github.com/edotau/claude-code/internal/provider/routing/table"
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
	clearOverlayCache()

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

func seedUnifiedWorkspaceInventory(t *testing.T) (*registry.Registry, *models.Catalog, reach.Inventory) {
	t.Helper()
	srvCheck := testReachCheck("dev", reach.GroupServing, "claude-sonnet-5-5", "databricks-claude-sonnet-5-5")
	gwLegacy := reach.Check{
		Schema: reach.MatrixSchema,
		Cell: reach.Cell{
			Provider: route.ProviderAIGateway, Profile: "gw-dev", Group: reach.GroupGateway,
			Model: "claude-sonnet-5-5", Host: "https://dev.example", Auth: reach.AuthM2M,
		},
		Served: "system.ai.claude-sonnet-5-5", Wire: route.WireAnthropic,
		Endpoint: "https://dev.example/ai-gateway/anthropic/v1/messages", Status: reach.CheckOK,
		HTTPStatus: 200, CheckedAt: time.Now().UTC(),
	}
	dir := seedTestReachDB(t, srvCheck, gwLegacy)
	clearOverlayCache()
	reg, err := registry.Load(assets.ProviderDefaults(), []byte(`{"schema":1,"providers":{"databricks":{
		"id":"databricks","profiles":{"dev":{
			"id":"dev","provider":"databricks","workspace_host":"https://dev.example",
			"auth":{"kind":"oauth","m2m":{"client_id":"sp-client","client_secret_ref":"@secret:DATABRICKS_DEV_M2M"},"u2m":{"secret_ref":"@secret:DATABRICKS_DEV_OAUTH"}}
		}}
	}}}`))
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	cat, err := models.LoadJSON(assets.ModelDefaults())
	if err != nil {
		t.Fatalf("models.LoadJSON: %v", err)
	}
	inv, err := buildGatewayInventory(
		context.Background(), "", reg, cat, filepath.Join(dir, "state", "providers"),
		time.Now().UTC(), inventoryFilter{agent: route.AgentClaude},
	)
	if err != nil {
		t.Fatalf("buildGatewayInventory: %v", err)
	}
	return reg, cat, inv
}

func TestUnifiedWorkspaceExpandsPrincipalsAndSurfaces(t *testing.T) {
	reg, cat, inv := seedUnifiedWorkspaceInventory(t)
	tbl, _ := table.LoadJSON([]byte(`{"schema":1,"pool":"databricks"}`))
	planSrv, err := pick.Plan(pick.Input{
		Overlay:   route.Overlay{Agent: route.AgentClaude, Pool: route.PoolDatabricks, Model: "claude-sonnet-5-5", Fallback: route.FallbackAgents},
		Inventory: inv, Catalog: cat, Table: tbl, Now: time.Now().UTC(),
	})
	if err != nil || len(planSrv.Hops) < 2 {
		t.Fatalf("PoolDatabricks plan = (%+v, %v), want [m2m, oauth] serving hops", planSrv.Hops, err)
	}
	StampRoutePlan(reg, &planSrv)
	if planSrv.Hops[0].Route.PrincipalAuth() != "m2m" || planSrv.Hops[0].Route.Surface != route.SurfaceServing ||
		planSrv.Hops[0].Route.Served != "databricks-claude-sonnet-5-5" || planSrv.Hops[1].Route.PrincipalAuth() != "oauth" {
		t.Fatalf("PoolDatabricks hops = %+v, want m2m serving first then oauth serving", planSrv.Hops)
	}

	planGW, err := pick.Plan(pick.Input{
		Overlay:   route.Overlay{Agent: route.AgentClaude, Pool: route.PoolAIGateway, Model: "claude-sonnet-5-5"},
		Inventory: inv, Catalog: cat, Table: tbl, Now: time.Now().UTC(),
	})
	if err != nil || len(planGW.Hops) == 0 {
		t.Fatalf("PoolAIGateway plan = (%+v, %v), want gateway hop", planGW.Hops, err)
	}
	StampRoutePlan(reg, &planGW)
	if planGW.Hops[0].Route.Provider != route.ProviderDatabricks ||
		planGW.Hops[0].Route.Surface != route.SurfaceGateway ||
		planGW.Hops[0].Route.Served != "system.ai.claude-sonnet-5-5" ||
		planGW.Hops[0].Route.PrincipalAuth() != "m2m" {
		t.Fatalf("PoolAIGateway hop[0] = %+v, want databricks/dev/m2m/gateway/system.ai.claude-sonnet-5-5", planGW.Hops[0].Route)
	}
}
