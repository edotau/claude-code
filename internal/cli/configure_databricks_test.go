package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/ops/configure"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/store/vault"
)

func seedDatabricksTestSandbox(t *testing.T) (*vault.Store, string, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	codexHome := filepath.Join(home, ".codex")
	ocDir := filepath.Join(home, ".config", "opencode")
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("OPENCODE_CONFIG_DIR", ocDir)
	t.Setenv(vault.EnvKeyVar, strings.Repeat("ab", 32))
	for _, dir := range []string{filepath.Join(home, ".claude", "state"), codexHome, ocDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte("# keep me\n[tui]\nanimations = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ocDir, "opencode.jsonc"), []byte("{\n  // keep comment\n  \"theme\": \"dark\"\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	store, _, _, err := vault.Init(context.Background(), vault.Options{Path: filepath.Join(home, ".claude", "state", "vault-v1.db")})
	if err != nil {
		t.Fatalf("vault.Init: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	// Seed one enabled Databricks profile with v2 structured auth so overlay round-trip matches live vaults.
	raw, err := registry.MarshalOverlay(map[route.ProviderID]registry.ProviderSpec{
		route.ProviderDatabricks: {
			ID:       route.ProviderDatabricks,
			AuthSpec: route.AuthSpec{Kind: "oauth"},
			Profiles: map[route.ProfileID]registry.ProfileSpec{
				"qa": {ID: "qa", BaseURL: "https://qa.example.com", AuthSpec: route.AuthSpec{Kind: "oauth"}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := configure.StoreOverlayJSON(store, configure.Providers, json.RawMessage(raw)); err != nil {
		t.Fatalf("StoreOverlayJSON v2 providers: %v", err)
	}
	return store, filepath.Join(codexHome, "config.toml"), filepath.Join(ocDir, "opencode.jsonc")
}

func TestDatabricksOnlyApplyAndRevert(t *testing.T) {
	store, codexPath, ocPath := seedDatabricksTestSandbox(t)
	ctx := context.Background()

	rep, err := applyDatabricksOnlyVault(store, false)
	if err != nil {
		t.Fatalf("applyDatabricksOnlyVault: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	applyDatabricksOnlyVendor(ctx, &rep, false)
	if !rep.Changed || rep.Pool != "databricks" || len(rep.PinnedAgents) != 5 || len(rep.DisabledProviders) != 4 {
		t.Fatalf("unexpected report: %+v", rep)
	}
	reopened, err := gateway.OpenVaultStore(ctx, "")
	if err != nil {
		t.Fatalf("reopen vault: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	assertDatabricksOnlyState(t, reopened, codexPath, ocPath)

	// Simulate intervening user edits made while in Databricks-only mode; surgical revert must preserve them.
	codexRaw, _ := os.ReadFile(codexPath)
	codexEdited := strings.Replace(string(codexRaw), "animations = false", "animations = false\nscroll_speed = 2", 1)
	if err := os.WriteFile(codexPath, []byte(codexEdited), 0o644); err != nil {
		t.Fatal(err)
	}
	ocRaw, _ := os.ReadFile(ocPath)
	ocEdited := strings.Replace(string(ocRaw), `"theme": "dark"`, `"theme": "dark", "scroll": {"speed": 2}`, 1)
	if err := os.WriteFile(ocPath, []byte(ocEdited), 0o644); err != nil {
		t.Fatal(err)
	}

	rev, err := revertDatabricksOnly(reopened, false)
	if err != nil || !rev.Changed {
		t.Fatalf("revertDatabricksOnly = (%+v, %v)", rev, err)
	}
	assertDatabricksRevertedState(t, reopened, codexPath, ocPath)
	codexAfter, _ := os.ReadFile(codexPath)
	if !strings.Contains(string(codexAfter), "scroll_speed = 2") {
		t.Fatalf("surgical revert dropped intervening codex user edit:\n%s", codexAfter)
	}
	ocAfter, _ := os.ReadFile(ocPath)
	if !strings.Contains(string(ocAfter), `"scroll"`) {
		t.Fatalf("surgical revert dropped intervening opencode user edit:\n%s", ocAfter)
	}
}

func assertDatabricksOnlyState(t *testing.T, store *vault.Store, codexPath, ocPath string) {
	t.Helper()
	records, err := gateway.LoadAgentRecords(store)
	if err != nil {
		t.Fatal(err)
	}
	for _, ag := range []route.AgentID{route.AgentClaude, route.AgentCodex, route.AgentCopilot, route.AgentGemini, route.AgentOpencode} {
		if records.Agents[ag].Provider != route.ProviderDatabricks {
			t.Fatalf("agent %s not pinned to databricks: %+v", ag, records.Agents[ag])
		}
	}
	reg, err := gateway.LoadProviderRegistry(store)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range databricksHostedDisable {
		if spec, ok := reg.Provider(p); !ok || !spec.Disabled {
			t.Fatalf("provider %s should be disabled in databricks-only mode", p)
		}
	}
	codexRaw, _ := os.ReadFile(codexPath)
	if !strings.Contains(string(codexRaw), `model_provider = "claude-code"`) || !strings.Contains(string(codexRaw), "# keep me") {
		t.Fatalf("codex config.toml missing proxy provider or comment:\n%s", codexRaw)
	}
	ocRaw, _ := os.ReadFile(ocPath)
	if !strings.Contains(string(ocRaw), "CLAUDE_CODE_DISPATCH_TOKEN") || !strings.Contains(string(ocRaw), "// keep comment") {
		t.Fatalf("opencode.jsonc missing proxy provider or comment:\n%s", ocRaw)
	}
}

func assertDatabricksRevertedState(t *testing.T, store *vault.Store, codexPath, ocPath string) {
	t.Helper()
	recordsAfter, _ := gateway.LoadAgentRecords(store)
	if len(recordsAfter.Agents) != 0 {
		t.Fatalf("agent records not cleared on revert: %+v", recordsAfter.Agents)
	}
	codexAfter, _ := os.ReadFile(codexPath)
	if strings.Contains(string(codexAfter), "model_provider") {
		t.Fatalf("codex config.toml not restored on revert:\n%s", codexAfter)
	}
	var ocDoc map[string]any
	ocAfter, _ := os.ReadFile(ocPath)
	if err := json.Unmarshal([]byte(strings.ReplaceAll(string(ocAfter), "// keep comment\n", "")), &ocDoc); err != nil {
		t.Fatalf("opencode after revert invalid: %v", err)
	}
	if _, has := ocDoc["providers"]; has {
		t.Fatalf("opencode.jsonc providers not removed on revert: %s", ocAfter)
	}
}
