package pi

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	var doc struct {
		Schema    string                    `json:"$schema"`
		Providers map[string]map[string]any `json:"providers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal modelsJSON: %v", err)
	}
	if doc.Schema != poolModelsSchema {
		t.Fatalf("modelsJSON $schema = %q, want %q", doc.Schema, poolModelsSchema)
	}
	prov := doc.Providers[providerName]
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

func TestBuiltinCodeModeConfigAndPool(t *testing.T) {
	d, err := New(route.AgentClaude, "/bin/pi", Options{PoolRun: func(context.Context, PoolRequest, func([]byte) error) error { return nil }})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	onSpec := subagents.LaunchSpec{
		Route: route.Resolved{Model: "fixture-m", ViaProxy: true, Profile: "prod"}, Tools: true,
		Abilities: []subagents.AbilityPlan{{Ability: subagents.AbilityCodeMode, Used: subagents.ViaHarness}},
	}
	onlySpec := subagents.LaunchSpec{
		Route: onSpec.Route, Tools: true,
		Abilities: []subagents.AbilityPlan{{Ability: subagents.AbilityCodeOnly, Used: subagents.ViaHarness}},
	}
	if !canUsePool(d, onSpec) {
		t.Fatal("canUsePool(code_mode) = false, want true")
	}
	if canUsePool(d, onlySpec) {
		t.Fatal("canUsePool(code_only) = true, want false (cold run writes settings.json mode=only)")
	}
	for _, tc := range []struct {
		spec subagents.LaunchSpec
		mode string
	}{{onSpec, `"mode":"on"`}, {onlySpec, `"mode":"only"`}} {
		argv := d.buildArgv(tc.spec, "")
		for _, want := range []string{"-e", "builtin:codemode", "--tools", "+codemode"} {
			if !slices.Contains(argv, want) {
				t.Fatalf("buildArgv missing %q: %v", want, argv)
			}
		}
		if got := string(settingsJSON(tc.spec, "")); !strings.Contains(got, tc.mode) {
			t.Fatalf("settingsJSON = %q, want %s", got, tc.mode)
		}
		if plans := resolveAbilities(tc.spec.Abilities, ""); len(plans) != 1 || !plans[0].Applied {
			t.Fatalf("resolveAbilities = %+v, want applied", plans)
		}
	}
	prompt, err := poolSetupPrompt(PoolRequest{CodeMode: "on"})
	if err != nil || !strings.Contains(prompt, `"codemode":"on"`) {
		t.Fatalf("poolSetupPrompt = (%q, %v), want codemode=on", prompt, err)
	}
}

func TestPiReadOnlyToolsAndLongSystemPromptFile(t *testing.T) {
	d, err := New(route.AgentClaude, "/bin/pi", Options{})
	if err != nil {
		t.Fatal(err)
	}
	spec := subagents.LaunchSpec{
		Route: route.Resolved{Model: "fixture-m"}, Tools: true, ReadOnly: true,
		SystemPrompt: strings.Repeat("x", inlineSystemMax+32),
	}
	dir := t.TempDir()
	if err := writeSystemPromptFile(dir, &spec); err != nil {
		t.Fatalf("writeSystemPromptFile: %v", err)
	}
	if spec.SystemPrompt != filepath.Join(dir, "system.md") {
		t.Fatalf("SystemPrompt = %q, want system.md path", spec.SystemPrompt)
	}
	raw, err := os.ReadFile(spec.SystemPrompt)
	if err != nil || len(raw) != inlineSystemMax+32 {
		t.Fatalf("ReadFile(system.md) = (%d, %v)", len(raw), err)
	}
	argv := d.buildArgv(spec, "")
	if !slices.Contains(argv, "read,bash,grep,find,ls") || !slices.Contains(argv, spec.SystemPrompt) {
		t.Fatalf("buildArgv(readOnly) = %v", argv)
	}
	prompt, err := poolSetupPrompt(PoolRequest{ReadOnly: true, AgentType: "Explore"})
	if err != nil || !strings.Contains(prompt, `"disallow_write":true`) || !strings.Contains(prompt, `"Explore"`) {
		t.Fatalf("poolSetupPrompt(readOnly) = (%q, %v)", prompt, err)
	}
}
