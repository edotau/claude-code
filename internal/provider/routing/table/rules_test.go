package table

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
)

func TestLoadJSONAndRotation(t *testing.T) {
	raw := []byte(`{
		"schema": 1,
		"tiers": {"standard": {"auto": [
			{"agent":"claude","provider":"databricks","model":"claude-sonnet-4"},
			{"agent":"codex","provider":"openai","model":"gpt-5"}
		]}},
		"pins": {
			"codex": {"provider":"openai","model":"gpt-5"},
			"claude": {"provider":"databricks","profile":"acct","model":"claude-sonnet-4"}
		},
		"fallbacks": {
			"claude": [{"provider":"anthropic","model":"claude-sonnet-4"}]
		}
	}`)
	tbl, err := LoadJSON(raw)
	if err != nil {
		t.Fatalf("LoadJSON() error = %v", err)
	}
	if tbl.DefaultPool() != route.PoolClaude {
		t.Fatalf("DefaultPool() = %q; want %q", tbl.DefaultPool(), route.PoolClaude)
	}
	entries := tbl.Entries(route.TierStandard, route.PoolDatabricks)
	if len(entries) != 2 || entries[0].Agent != route.AgentClaude || entries[1].Agent != route.AgentCodex {
		t.Fatalf("Entries(cursor 0) = %+v; want [claude, codex]", entries)
	}
	rotated := tbl.WithCursor(1)
	if tbl.Cursor() != 0 || rotated.Cursor() != 1 {
		t.Fatalf("cursors = orig %d, rotated %d; want 0, 1", tbl.Cursor(), rotated.Cursor())
	}
	rotEntries := rotated.Entries(route.TierStandard, route.PoolAuto)
	if len(rotEntries) != 2 || rotEntries[0].Agent != route.AgentCodex || rotEntries[1].Agent != route.AgentClaude {
		t.Fatalf("Entries(cursor 1) = %+v; want [codex, claude]", rotEntries)
	}
	pins := tbl.Pins()
	if len(pins) != 2 || pins[0].Agent != route.AgentClaude || pins[1].Agent != route.AgentCodex {
		t.Fatalf("Pins() = %+v; want sorted [claude, codex]", pins)
	}
	fbs := tbl.Fallbacks(route.AgentClaude)
	fbs[0].Model = "mutated"
	if again := tbl.Fallbacks(route.AgentClaude); again[0].Model != "claude-sonnet-4" {
		t.Fatalf("Fallbacks() aliased internal slice: got %+v", again)
	}
}

func TestTableClassifierCopy(t *testing.T) {
	tbl, err := LoadJSON([]byte(`{"schema":1,"classifier":["jev","fast"]}`))
	if err != nil {
		t.Fatalf("LoadJSON() error = %v", err)
	}
	cls := tbl.Classifier()
	if len(cls) != 2 || cls[0] != "jev" || cls[1] != "fast" {
		t.Fatalf("Classifier() = %v; want [jev fast]", cls)
	}
	cls[0] = "mutated"
	if again := tbl.Classifier(); len(again) != 2 || again[0] != "jev" {
		t.Fatalf("Classifier() aliased internal slice: got %v", again)
	}
	if got := (*Table)(nil).Classifier(); got != nil {
		t.Fatalf("nil Table.Classifier() = %v; want nil", got)
	}
}

func TestLoadJSONRejectsInvalid(t *testing.T) {
	bad := [][]byte{
		[]byte(""),
		[]byte("[]"),
		[]byte(`{"schema":2}`),
		[]byte(`{"pool":"bogus"}`),
		[]byte(`{"tiers":{"bogus":{"auto":[]}}}`),
		[]byte(`{"pins":{"claude":{"provider":"bad","model":"m"}}}`),
		[]byte(`{"fallbacks":{"claude":[{"agent":"codex","provider":"openai","model":"gpt-5"}]}}`),
	}
	for i, raw := range bad {
		if _, err := LoadJSON(raw); err == nil {
			t.Errorf("case %d: LoadJSON(%s) = nil; want error", i, raw)
		}
	}
}

func TestTableAgentPoolsRoundTrip(t *testing.T) {
	raw := []byte(`{
		"schema": 1,
		"agent_pools": {
			"default": "opencode-pi",
			"profiles": {
				"opencode-pi": {
					"middle": {"agent_type": "opencode", "route": {"agent": "opencode", "runner": "serve"}, "warm_workers": 2, "max_workers": 4},
					"leaf": {"agent_type": "claude", "route": {"runner": "pi"}, "warm_workers": 2, "max_workers": 12}
				}
			}
		}
	}`)
	tbl, err := LoadJSON(raw)
	if err != nil {
		t.Fatalf("LoadJSON: %v", err)
	}
	topo, ok := tbl.PoolTopology("")
	if !ok || topo.Middle.AgentType != "opencode" || topo.Leaf.MaxWorkers != 12 {
		t.Fatalf("PoolTopology = (%+v, %v)", topo, ok)
	}
	if _, err := LoadJSON([]byte(`{"schema":1,"agent_pools":{"default":"missing","profiles":{}}}`)); err == nil {
		t.Fatal("expected error for missing default pool profile")
	}
}
