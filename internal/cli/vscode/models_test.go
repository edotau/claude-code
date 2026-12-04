package vscode

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/catalog"
	"github.com/edotau/claude-code/internal/routing/databricks/serving"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// testBase stands in for the running proxy's base URL.
const testBase = "http://127.0.0.1:1"

// seedDatabricks registers dev (signed in, cached listing), prod (signed in, cold) and qa (signed out).
func seedDatabricks(t *testing.T) {
	t.Helper()
	vaulttest.UseKeyring(t)
	t.Setenv("DEV_TOKEN", "blurfle-dev-workspace-mash")
	t.Setenv("PROD_TOKEN", "blurfle-prod-workspace-mash")
	row := func(name, env string) string {
		return `"` + name + `":{"preset":"databricks","host":"https://` + name + `.cloud.databricks.com",` +
			`"auth":{"type":"key","env":"` + env + `"}}`
	}
	vaulttest.Put(t, vault.Overlay, "providers", `{"providers":{"databricks":{`+row("dev", "DEV_TOKEN")+","+
		row("qa", "QA_TOKEN")+","+row("prod", "PROD_TOKEN")+`}}}`)
	reg, err := providers.Load()
	if err != nil {
		t.Fatal(err)
	}
	p := reg.Providers["dev"]
	scope, err := serving.NewScope(p, "subject-dev")
	if err != nil {
		t.Fatal(err)
	}
	snap := serving.Snapshot{Schema: 1, Scope: scope, DiscoveredAt: time.Now().UTC(), Models: []providers.ModelInfo{
		{ID: "databricks-claude-opus-5-5", Task: "llm/v1/chat", Ready: "READY"},
		{ID: "databricks-gpt-6-1-sol", Task: "llm/v1/chat", Ready: "READY"},
		{ID: "databricks-qwen3-next-80b", Task: "llm/v1/chat", Ready: "READY"},
		{ID: "databricks-gte-large-en", Task: "llm/v1/embeddings", Ready: "READY"},
		{ID: "databricks-llama-9", Task: "llm/v1/chat", Ready: "NOT_READY"},
	}}
	if err := serving.Save(p, snap); err != nil {
		t.Fatal(err)
	}
	seedPassed(t, "dev", "databricks-claude-opus-5-5", "databricks-gpt-6-1-sol", "databricks-qwen3-next-80b")
	orig := routerBase
	routerBase = func(context.Context) string { return testBase }
	t.Cleanup(func() { routerBase = orig })
}

// --models lists dev's three READY chat endpoints with the session base, whatever the chat models file holds.
func TestPrintModelsListsDevEndpoints(t *testing.T) {
	seedDatabricks(t)
	var buf bytes.Buffer
	if err := printModels(&buf); err != nil {
		t.Fatal(err)
	}
	var out struct {
		Profiles []struct {
			Profile, Host, Base string
			Models              []catalog.ModelEntry
		}
	}
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil || len(out.Profiles) != 1 {
		t.Fatalf("print = %s (%v)", buf.Bytes(), err)
	}
	p := out.Profiles[0]
	if p.Profile != "dev" || p.Host != "https://dev.cloud.databricks.com" || p.Base != testBase+"/p/dev" || len(p.Models) != 3 {
		t.Fatalf("profile = %+v, want dev at %s with host and 3 models", p, testBase+"/p/dev")
	}
	assertTypedModelEntry(t, p.Models[0], p.Host)
}

func assertTypedModelEntry(t *testing.T, m catalog.ModelEntry, host string) {
	t.Helper()
	if m.ModelID == "" || m.Host != host || m.State != catalog.StateReady || !m.Valid {
		t.Fatalf("model[0] = %+v, want typed unified fields", m)
	}
}

// seedPassed saves an ok probe on profile for each id.
func seedPassed(t *testing.T, profile string, ids ...string) {
	t.Helper()
	results := make([]serving.CheckResult, len(ids))
	for i, id := range ids {
		results[i] = serving.CheckResult{ID: catalog.ID(id), Status: serving.StatusOK}
	}
	if err := catalog.SaveCheckCache(catalog.CheckCache{Provider: profile, Results: results}); err != nil {
		t.Fatal(err)
	}
}

// An endpoint with no route or a failed probe is left out; the Responses one carries statefulResponses=false.
func TestProfileModelsDropsUnroutableEndpoint(t *testing.T) {
	p := &providers.Provider{Name: "dev", Preset: providers.PresetDatabricks,
		Routes: map[string]string{providers.ProtocolResponses: "https://dev.cloud.databricks.com/serving-endpoints"}}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if err := catalog.SaveCheckCache(catalog.CheckCache{Provider: "dev", Results: []serving.CheckResult{
		{ID: catalog.ID("databricks-gpt-6-1-sol"), Status: serving.StatusOK},
		{ID: catalog.ID("databricks-qwen3-next-80b"), Status: serving.StatusOK},
		{ID: catalog.ID("databricks-gpt-6-luna"), Status: serving.StatusFail},
	}}); err != nil {
		t.Fatal(err)
	}
	entries := catalog.EntriesFromInfos(p, []providers.ModelInfo{
		{ID: "databricks-gpt-6-1-sol", Task: "llm/v1/chat", Ready: "READY"},
		{ID: "databricks-qwen3-next-80b", Task: "llm/v1/chat", Ready: "READY"},
		{ID: "databricks-gpt-6-luna", Task: "llm/v1/chat", Ready: "READY"},
	}, catalog.SourceSnapshot, time.Now().UTC())
	got := profileModels(p, entries)
	if len(got) != 1 || got[0].ModelID != "databricks-gpt-6-1-sol" || got[0].Wire != providers.ProtocolResponses ||
		got[0].StatefulResponses == nil || *got[0].StatefulResponses {
		t.Fatalf("models = %+v, want only the stateless Responses endpoint (no openai route for qwen, failed probe for luna)", got)
	}
}

// rewriteCache decodes the probe cache file, applies edit to its top-level fields and writes it back.
func rewriteCache(t *testing.T, edit func(top map[string]json.RawMessage)) {
	t.Helper()
	b, err := os.ReadFile(catalog.CheckCachePath())
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil {
		t.Fatal(err)
	}
	edit(top)
	if b, err = json.Marshal(top); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(catalog.CheckCachePath(), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// probeUnchecked skips a profile with a current probe cache and probes one whose entry is missing or another schema.
func TestProbeUncheckedOnlyStaleProfiles(t *testing.T) {
	seedDatabricks(t)
	var probed []string
	orig := checkUsable
	checkUsable = func(p *providers.Provider, _ []providers.ModelInfo, _, _ []string, _ bool, _ time.Duration,
	) ([]serving.CheckResult, error, error) {
		probed = append(probed, p.Name)
		return nil, nil, nil
	}
	t.Cleanup(func() { checkUsable = orig })
	probeUnchecked(context.Background())
	if len(probed) != 0 {
		t.Fatalf("probed %v with a current cache, want none", probed)
	}
	rewriteCache(t, func(top map[string]json.RawMessage) { top["schema"] = json.RawMessage("2") })
	probeUnchecked(context.Background())
	if len(probed) != 1 || probed[0] != "dev" {
		t.Fatalf("probed %v after a schema change, want [dev] (prod has no listing, qa is signed out)", probed)
	}
	// Rewriting under the current schema (the stale file reads as empty), then dropping dev's entry beside qa's.
	probed = nil
	seedPassed(t, "dev", "databricks-gpt-6-1-sol")
	seedPassed(t, "qa", "databricks-gpt-6-1-sol")
	rewriteCache(t, func(top map[string]json.RawMessage) {
		var profiles map[string]json.RawMessage
		if err := json.Unmarshal(top["profiles"], &profiles); err != nil {
			t.Fatal(err)
		}
		delete(profiles, "dev")
		b, _ := json.Marshal(profiles)
		top["profiles"] = b
	})
	probeUnchecked(context.Background())
	if len(probed) != 1 || probed[0] != "dev" {
		t.Fatalf("probed %v with dev's entry missing, want [dev]", probed)
	}
}
