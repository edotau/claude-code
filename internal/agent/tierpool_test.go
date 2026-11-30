package agent

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/router"
)

func withTestPiRow(t *testing.T) {
	t.Helper()
	addRow(Schema{Name: agentid.Pi, CLI: CLI{
		Binary:   agentid.Pi,
		Dialects: []string{providers.ProtocolAnthropic, providers.ProtocolResponses, providers.ProtocolOpenAI},
	}})
	t.Cleanup(func() {
		rosterRows = slices.DeleteFunc(rosterRows, func(r Schema) bool { return r.Name == agentid.Pi })
	})
}

func tierPoolTestFixture(t *testing.T) (*providers.Registry, *router.RouteTable, []Option) {
	t.Helper()
	withTestPiRow(t)
	reg := &providers.Registry{Providers: map[string]*providers.Provider{
		"anth": {Name: "anth", Provider: "anthropic", Protocol: providers.ProtocolAnthropic,
			BaseURL: "https://api.example.invalid", Models: map[string]string{models.Opus: "claude-opus-5-5"}},
		"ws-a": {Name: "ws-a", Provider: "databricks", Preset: providers.PresetDatabricks,
			Routes: map[string]string{
				providers.ProtocolAnthropic: "https://a.example.invalid/anthropic",
				providers.ProtocolResponses: "https://a.example.invalid/responses",
				providers.ProtocolOpenAI:    "https://a.example.invalid/openai",
			}},
		"ws-b": {Name: "ws-b", Provider: "databricks", Preset: providers.PresetDatabricks,
			Routes: map[string]string{
				providers.ProtocolAnthropic: "https://b.example.invalid/anthropic",
				providers.ProtocolResponses: "https://b.example.invalid/responses",
				providers.ProtocolOpenAI:    "https://b.example.invalid/openai",
			}},
		"gh-login": {Name: "gh-login", Provider: "github", Auth: providers.Auth{Login: agentid.Copilot}},
		"goog-key": {Name: "goog-key", Provider: "google", Auth: providers.Auth{Login: agentid.Gemini}},
	}}
	table := &router.RouteTable{Rows: map[string]map[string]router.Cell{
		agentid.Claude:  {models.Opus: {Model: "claude-opus-5-5"}},
		agentid.Copilot: {models.Opus: {Model: "claude-opus-5.5"}},
		agentid.Gemini:  {models.Opus: {Model: "gemini-4-argon"}},
	}}
	wsModels := []string{"databricks-claude-opus-5-5", "databricks-gpt-6-1-sol"}
	rows := []Option{
		{Agent: agentid.Claude, Provider: "anthropic", Profile: "anth", Ready: true},
		{Agent: agentid.Pi, Provider: "databricks", Profile: "ws-a", Ready: true, Models: wsModels},
		{Agent: agentid.Pi, Provider: "databricks", Profile: "ws-b", Ready: true, Models: wsModels},
		{Agent: agentid.Copilot, Provider: "github", Profile: "gh-login", Ready: true},
		{Agent: agentid.Gemini, Provider: "google", Profile: "goog-key", Ready: true},
	}
	return reg, table, rows
}

func TestTierPoolHybridAndCrossVendorSpread(t *testing.T) {
	vaulttest.Use(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	reg, table, rows := tierPoolTestFixture(t)
	now := time.Now()
	pool := TierPool(reg, table, rows, "deep", "", now)
	if len(pool) != 7 {
		t.Fatalf("deep hybrid pool = %d slots (%+v), want 7", len(pool), pool)
	}
	assertHybridRunners(t, pool)
	seen := map[string]int{}
	for range len(pool) {
		slot, _, err := PickTierSlot(context.Background(), reg, table, rows, "deep", "", now)
		if err != nil {
			t.Fatal(err)
		}
		seen[slot.Key()]++
	}
	if len(seen) != len(pool) {
		t.Fatalf("rotated unique slots = %d (%v), want %d", len(seen), seen, len(pool))
	}
	rows[2].Ready = false
	shrunk := TierPool(reg, table, rows, "deep", "", now)
	if len(shrunk) != 5 || slices.ContainsFunc(shrunk, func(s TierSlot) bool { return s.Profile == "ws-b" }) {
		t.Fatalf("after dropping ws-b: pool = %+v, want 5 slots without ws-b", shrunk)
	}
}

func assertHybridRunners(t *testing.T, pool []TierSlot) {
	t.Helper()
	runners := map[string]string{}
	for _, s := range pool {
		runners[s.Key()] = s.Agent
	}
	want := map[string]string{
		"anth/claude-opus-5-5":            agentid.Claude,
		"gh-login/claude-opus-5.5":        agentid.Copilot,
		"ws-a/databricks-claude-opus-5-5": agentid.Pi,
		"ws-b/databricks-gpt-6-1-sol":     agentid.Pi,
	}
	for k, w := range want {
		if runners[k] != w {
			t.Fatalf("runner[%s] = %q, want %q (all=%v)", k, runners[k], w, runners)
		}
	}
}

func TestTierPoolManualAgentFilter(t *testing.T) {
	vaulttest.Use(t)
	reg, table, rows := tierPoolTestFixture(t)
	now := time.Now()
	gem := TierPool(reg, table, rows, "deep", agentid.Gemini, now)
	if len(gem) != 1 || gem[0].Agent != agentid.Gemini || gem[0].Profile != "goog-key" {
		t.Fatalf("manual --agent gemini pool = %+v, want only goog-key on gemini", gem)
	}
	piOnly := TierPool(reg, table, rows, "deep", agentid.Pi, now)
	badPi := func(s TierSlot) bool { return s.Agent != agentid.Pi || s.Profile == "anth" || s.Profile == "gh-login" }
	if len(piOnly) < 4 || slices.ContainsFunc(piOnly, badPi) {
		t.Fatalf("manual --agent pi pool = %+v, want >=4 proxy-routed pi slots", piOnly)
	}
}

func TestTierPoolModelRoutesAuto(t *testing.T) {
	vaulttest.Use(t)
	reg, table, rows := tierPoolTestFixture(t)
	reg.Routing.ModelRoutes = map[string][]string{models.Opus: {"databricks:auto", "anthropic:auto"}}
	scoped := TierPool(reg, table, rows, "deep", "", time.Now())
	other := func(s TierSlot) bool { return s.Provider != "databricks" && s.Provider != "anthropic" }
	if len(scoped) != 5 || slices.ContainsFunc(scoped, other) {
		t.Fatalf("modelRoutes databricks:auto+anthropic:auto pool = %+v, want 5 slots", scoped)
	}
}

func TestSelectAgentAuto(t *testing.T) {
	ag, def, err := SelectAgent(AutoModel, nil)
	if err != nil || ag != agentid.Claude || def != nil {
		t.Fatalf("SelectAgent(auto) = (%q, %v, %v), want (claude, nil, nil)", ag, def, err)
	}
}
