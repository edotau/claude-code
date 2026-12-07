package pi

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
)

func TestDriverNewConfigAndArgv(t *testing.T) {
	if _, err := New("pi", "/bin/pi", Options{}); err == nil {
		t.Fatal("New with runner name as agent succeeded, want error")
	}
	if _, err := New(route.AgentClaude, "", Options{}); err == nil {
		t.Fatal("New with empty binary succeeded, want error")
	}
	d, err := New(route.AgentClaude, "/bin/pi", Options{CodeModeExt: "/ext/code.ts", SessionDir: "/tmp/sess"})
	if err != nil || d.Agent() != route.AgentClaude || !slices.Equal(d.Runners(), []route.Runner{route.RunnerPi}) {
		t.Fatalf("New = (%+v, %v), want claude/[pi]", d, err)
	}
	raw, err := modelsJSON(route.Resolved{
		Wire: route.WireGemini, Endpoint: "https://devhost/gemini/", Model: "fixture-gem", Effort: route.EffortHigh,
	}, "GEMINI_API_KEY", PoolModelFacts{})
	if err != nil {
		t.Fatalf("modelsJSON: %v", err)
	}
	var doc map[string]map[string]map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal modelsJSON: %v", err)
	}
	prov := doc["providers"][providerName]
	if prov["baseUrl"] != "https://devhost/gemini/v1beta" || prov["apiKey"] != "$GEMINI_API_KEY" {
		t.Fatalf("provider config = %+v, want /v1beta suffix and env-var reference", prov)
	}
	if _, err := modelsJSON(route.Resolved{Wire: "unknown", Endpoint: "https://devhost"}, "", PoolModelFacts{}); err == nil {
		t.Fatal("modelsJSON with unknown wire succeeded, want error")
	}
	if got := keyEnvName("", []string{"PATH=/bin", "CUSTOM_AUTH_TOKEN=opaque-val"}); got != "CUSTOM_AUTH_TOKEN" {
		t.Fatalf("keyEnvName = %q, want CUSTOM_AUTH_TOKEN", got)
	}
	argv := d.buildArgv(subagents.LaunchSpec{
		Route: route.Resolved{Model: "fixture-m", Effort: route.EffortLow}, SessionID: "s1",
		Abilities: []subagents.AbilityPlan{{Ability: subagents.AbilityCodeOnly, Used: subagents.ViaHarness}},
	}, "")
	for _, want := range []string{"--mode", "rpc", "--model", "fixture-m", "--thinking", "low", "--session-id", "s1", "-e", "/ext/code.ts", "--no-builtin-tools"} {
		if !slices.Contains(argv, want) {
			t.Fatalf("buildArgv missing %q: %v", want, argv)
		}
	}
}
