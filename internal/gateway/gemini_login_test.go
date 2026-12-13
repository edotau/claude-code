package gateway

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/store/vault"
)

func resetAgyQuotaProbe(t *testing.T, fn func(context.Context) ([]byte, bool, error)) {
	t.Helper()
	prev := probeAgyUsage
	probeAgyUsage = fn
	agyQuotaCache.mu.Lock()
	agyQuotaCache.snap = agyQuotaSnapshot{}
	agyQuotaCache.mu.Unlock()
	t.Cleanup(func() {
		probeAgyUsage = prev
		agyQuotaCache.mu.Lock()
		agyQuotaCache.snap = agyQuotaSnapshot{}
		agyQuotaCache.mu.Unlock()
	})
}

func clearOverlayCache() {
	overlayCache.mu.Lock()
	overlayCache.snap = nil
	overlayCache.mu.Unlock()
}

func seedGeminiCascadeVault(t *testing.T) (string, vault.Options) {
	t.Helper()
	ctx := context.Background()
	gwCarbon := testReachCheck("dev", reach.GroupGateway, "gemini-4-carbon", "system.ai.gemini-4-carbon")
	gwCarbon.Wire = route.WireGemini
	gwCarbon.Endpoint = "https://dev.example/ai-gateway/gemini/v1beta"
	dir := seedTestReachDB(t, gwCarbon)

	vaultPath := filepath.Join(dir, "vault-v1.db")
	t.Setenv("CLAUDE_CODE_VAULT_KEY_FILE", filepath.Join(dir, "vault.key"))
	opts := vault.Options{Path: vaultPath}
	store, _, _, err := vault.Init(ctx, opts)
	if err != nil {
		t.Fatalf("vault.Init: %v", err)
	}
	if err := store.SetOverlay("providers", []byte(`{"schema":1,"providers":{
		"databricks":{"id":"databricks","profiles":{
			"dev":{"id":"dev","provider":"databricks","endpoint":{"host":"dev.example"},"auth":{"kind":"m2m"}}
		}},
		"google":{"id":"google","wire":"gemini","endpoint":{"base_url":"https://generativelanguage.googleapis.com/v1beta"},"profiles":{
			"work":{"id":"work","provider":"google","account":"@corp"}
		}}
	}}`)); err != nil {
		t.Fatalf("SetOverlay(providers): %v", err)
	}
	for k, v := range map[string]string{"DATABRICKS_DEV_M2M": "sp-secret", "GEMINI_API_KEY": "g-key", "GOOGLE_WORK_KEY": "w-key"} {
		if err := store.SetSecret(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	_ = store.Close()
	clearOverlayCache()
	return vaultPath, opts
}

func TestNaturalGeminiCascadeAcrossAgyGoogleAccountsAndAIGateway(t *testing.T) {
	ctx := context.Background()
	vaultPath, opts := seedGeminiCascadeVault(t)
	healthyJSON := []byte(`{"command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","remaining_fraction":0.25,"reset_time":"2099-01-01T00:00:00Z"}]}]}}}`)
	exhaustedJSON := []byte(`{"command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","remaining_fraction":0.0,"reset_time":"2099-01-01T00:00:00Z"}]}]}}}`)

	resetAgyQuotaProbe(t, func(context.Context) ([]byte, bool, error) { return healthyJSON, true, nil })
	selBare, ok, err := launchSelects(ctx, route.AgentGemini, launchFlags{vaultPath: vaultPath})
	if err != nil || !ok {
		t.Fatalf("launchSelects(bare) = (%+v, %v, %v)", selBare, ok, err)
	}
	if r, err := resolveLaunchRoute(ctx, route.AgentGemini, selBare); err != nil || r.Login != "google·agy" {
		t.Fatalf("bare healthy = (%s, %v), want google·agy", r.Login, err)
	}
	if r, err := resolveLaunchRoute(ctx, route.AgentGemini, launchFlags{provider: route.ProviderGoogle, vaultPath: vaultPath}); err != nil || r.Login != "google·agy" {
		t.Fatalf("--provider google healthy = (%s, %v), want google·agy", r.Login, err)
	}

	resetAgyQuotaProbe(t, func(context.Context) ([]byte, bool, error) { return exhaustedJSON, true, nil })
	rBare2, err := resolveLaunchRoute(ctx, route.AgentGemini, selBare)
	if err != nil || rBare2.Provider != route.ProviderGoogle || rBare2.Profile == "agy" {
		t.Fatalf("bare agy-exhausted = (%s, %v), want google API profile", rBare2.Login, err)
	}
	if r, err := resolveLaunchRoute(ctx, route.AgentGemini, launchFlags{provider: route.ProviderGoogle, vaultPath: vaultPath}); err != nil || r.Login != rBare2.Login {
		t.Fatalf("--provider google agy-exhausted = (%s, %v), want %s", r.Login, err, rBare2.Login)
	}
	selWork, _, _ := launchSelects(ctx, route.AgentGemini, launchFlags{account: "@corp", vaultPath: vaultPath})
	if r, err := resolveLaunchRoute(ctx, route.AgentGemini, selWork); err != nil || r.Login != "google·work" {
		t.Fatalf("--account @corp = (%s, %v), want google·work", r.Login, err)
	}
	reg, _ := launchRegistry(ctx, vaultPath)
	cat, _ := launchCatalog(ctx, vaultPath)
	lockedStore, err := vault.Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	gTabs := GoogleVSCodeChecks(ctx, lockedStore, reg, cat)
	_ = lockedStore.Close()
	if len(gTabs) != 2 || gTabs[0].Profile != "gemini-api" || gTabs[1].Profile != "work" {
		t.Fatalf("GoogleVSCodeChecks = %+v, want [gemini-api, work]", gTabs)
	}

	assertGeminiFinalFallbackToAIGateway(t, ctx, vaultPath, opts, selBare)
}

func assertGeminiFinalFallbackToAIGateway(t *testing.T, ctx context.Context, vaultPath string, opts vault.Options, selBare launchFlags) {
	t.Helper()
	store, err := vault.Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	_ = store.DeleteSecret(ctx, "GEMINI_API_KEY")
	_ = store.DeleteSecret(ctx, "GOOGLE_WORK_KEY")
	_ = store.Close()
	clearOverlayCache()
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_WORK_KEY", "")

	rFallback, err := resolveLaunchRoute(ctx, route.AgentGemini, selBare)
	if err != nil || !rFallback.Provider.IsDatabricksWorkspace() ||
		rFallback.Surface != route.SurfaceGateway || rFallback.Served != "system.ai.gemini-4-carbon" {
		t.Fatalf("bare final fallback = (%+v, %v), want databricks/gateway/system.ai.gemini-4-carbon", rFallback, err)
	}
	if _, err := resolveLaunchRoute(ctx, route.AgentGemini, launchFlags{provider: route.ProviderGoogle, vaultPath: vaultPath}); err == nil {
		t.Fatal("explicit --provider google widened off Google when all Google accounts were unavailable")
	}
}
