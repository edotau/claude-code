package gemini

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
)

func TestDriverMetadataArgvAndStdin(t *testing.T) {
	d := New("/bin/agy")
	if d.Agent() != route.AgentGemini || !slices.Equal(d.Runners(), []route.Runner{route.RunnerCLI}) || d.Abilities() != nil {
		t.Fatalf("metadata = (%q, %v, %v), want gemini/[cli]/nil", d.Agent(), d.Runners(), d.Abilities())
	}
	spec := subagents.LaunchSpec{
		Prompt: "explain", SystemPrompt: "be brief", SessionID: "conv-1", Tools: true,
		OutputSchema: []byte(`{"type":"object"}`),
		Route:        route.Resolved{Model: "fixture-gemini"},
	}
	argv := Argv(spec)
	for _, want := range []string{"--input-format", "stream-json", "--model", "fixture-gemini", "--conversation", "conv-1", "--json-schema", "--dangerously-skip-permissions", "-p="} {
		if !slices.Contains(argv, want) {
			t.Fatalf("Argv missing %q: %v", want, argv)
		}
	}
	noToolsSpec := subagents.LaunchSpec{Prompt: "answer", SystemPrompt: "sys", Tools: false}
	if slices.Contains(Argv(noToolsSpec), "--dangerously-skip-permissions") {
		t.Fatalf("tools=false Argv must omit skip-permissions: %v", Argv(noToolsSpec))
	}
	raw, err := stdinLine(noToolsSpec)
	if err != nil {
		t.Fatalf("stdinLine: %v", err)
	}
	var payload struct {
		Event   string            `json:"event"`
		Message map[string]string `json:"message"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.Event != "user" {
		t.Fatalf("stdinLine decoded = (%+v, %v), want user event JSON", payload, err)
	}
	if !strings.Contains(payload.Message["content"], "sys\n\nanswer") || !strings.HasPrefix(payload.Message["content"], toolLessPreamble) {
		t.Fatalf("stdin content = %q, want toolLessPreamble and system+prompt", payload.Message["content"])
	}
}

func TestArgvGatewayModelMapping(t *testing.T) {
	proxySpec := subagents.LaunchSpec{
		Route: route.Resolved{
			Agent: route.AgentGemini, Provider: route.ProviderGoogle, Profile: "gemini-api",
			Model: "gemini-3-8-flash", Effort: route.EffortHigh, ViaProxy: true,
		},
	}
	gotProxy := Argv(proxySpec)
	if !slices.Contains(gotProxy, "gemini-3.8-flash") || !slices.Contains(gotProxy, "--effort") || !slices.Contains(gotProxy, "high") {
		t.Fatalf("proxy Argv = %v, want --model gemini-3.8-flash --effort high", gotProxy)
	}
	dbxSpec := subagents.LaunchSpec{
		Route: route.Resolved{
			Agent: route.AgentGemini, Provider: route.ProviderDatabricks,
			Model: "databricks-gemini-3-flash",
		},
	}
	gotDBX := Argv(dbxSpec)
	if !slices.Contains(gotDBX, "gemini-3-flash-preview") {
		t.Fatalf("databricks Argv = %v, want --model gemini-3-flash-preview", gotDBX)
	}
}
