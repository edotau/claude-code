package launch

import (
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/route"
)

func TestAgentEndpointNormalization(t *testing.T) {
	codexProxy := route.Resolved{Agent: route.AgentCodex, Provider: route.ProviderDatabricks, Profile: "prod", Wire: route.WireResponses, ViaProxy: true}
	cases := []struct {
		in   string
		want string
	}{
		{"http://127.0.0.1:18765/p/prod", "http://127.0.0.1:18765/p/prod/v1"},
		{"http://127.0.0.1:18765/p/prod/v1", "http://127.0.0.1:18765/p/prod/v1"},
		{"http://127.0.0.1:18765/p/prod/responses", "http://127.0.0.1:18765/p/prod/v1"},
		{"http://127.0.0.1:18765/p/prod/v1/responses/", "http://127.0.0.1:18765/p/prod/v1"},
		{"http://127.0.0.1:18765/p/prod/chat/completions", "http://127.0.0.1:18765/p/prod/v1"},
	}
	for _, tc := range cases {
		if got := AgentEndpoint(codexProxy, Access{BaseURL: tc.in}); got != tc.want {
			t.Errorf("AgentEndpoint(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	// A profile named like an API leaf keeps its /p/<profile> tag; only what follows it is stripped.
	leafNamed := codexProxy
	leafNamed.Profile = "responses"
	for in, want := range map[string]string{
		"http://127.0.0.1:18765/p/responses":           "http://127.0.0.1:18765/p/responses/v1",
		"http://127.0.0.1:18765/p/responses/responses": "http://127.0.0.1:18765/p/responses/v1",
	} {
		if got := AgentEndpoint(leafNamed, Access{BaseURL: in}); got != want {
			t.Errorf("AgentEndpoint(%q) on profile responses = %q, want %q", in, got, want)
		}
	}
	nativeCodex := route.Resolved{Agent: route.AgentCodex, Provider: route.ProviderOpenAI, Profile: "chatgpt", Wire: route.WireResponses}
	if got := AgentEndpoint(nativeCodex, Access{BaseURL: "https://api.openai.com/v1", SignIn: true}); got != "" {
		t.Fatalf("AgentEndpoint(native chatgpt) = %q, want empty", got)
	}
}

func TestNativeSignInAndOverlayWiring(t *testing.T) {
	agyRoute := route.Resolved{
		Agent: route.AgentGemini, Provider: route.ProviderGoogle, Profile: "agy",
		Model: "gemini-4-argon", Wire: route.WireGemini, Effort: route.EffortHigh,
	}
	plan, err := Build(Target{
		Agent: route.AgentGemini, Bin: "agy", Route: agyRoute,
		HarnessEnv:     []string{"RTK_WRAP=1", "OVERRIDE_ME=default"},
		VendorSettings: `{"agentMode":"auto"}`,
	}, Access{SignIn: true}, []string{"OVERRIDE_ME=parent", "AGY_LLM_GATEWAY_URL=stale"})
	if err != nil {
		t.Fatalf("Build agy: %v", err)
	}
	wantArgv := []string{"agy", "--model", "Orchestrator (Argon)", "--settings", `{"agentMode":"auto"}`}
	if !slices.Equal(plan.Argv, wantArgv) {
		t.Fatalf("agy Argv = %v, want %v", plan.Argv, wantArgv)
	}
	if envLookup(plan.Env, "RTK_WRAP") != "1" || envLookup(plan.Env, "OVERRIDE_ME") != "parent" || envLookup(plan.Env, "AGY_LLM_GATEWAY_URL") != "" {
		t.Fatalf("agy Env layering wrong: %v", plan.Env)
	}

	// Direct Gemini API key strips /v1beta so agy genai does not double it and forwards --effort on plain model IDs.
	directGem := route.Resolved{Agent: route.AgentGemini, Provider: route.ProviderGoogle, Profile: "gemini-api", Model: "gemini-4-argon", Wire: route.WireGemini, Effort: route.EffortHigh}
	gPlan, err := Build(Target{Agent: route.AgentGemini, Bin: "agy", Route: directGem}, Access{BaseURL: "https://generativelanguage.googleapis.com/v1beta", Token: "tok"}, nil)
	if err != nil || envLookup(gPlan.Env, "AGY_LLM_GATEWAY_URL") != "https://generativelanguage.googleapis.com" || !slices.Contains(gPlan.Argv, "--effort") {
		t.Fatalf("direct gemini URL = %q argv = %v err=%v", envLookup(gPlan.Env, "AGY_LLM_GATEWAY_URL"), gPlan.Argv, err)
	}

	// Codex native ChatGPT login keeps OPENAI_API_KEY unset and emits no model_provider.
	cRoute := route.Resolved{Agent: route.AgentCodex, Provider: route.ProviderOpenAI, Profile: "chatgpt", Model: "gpt-6-1-sol", Wire: route.WireResponses, Effort: route.EffortHigh}
	cPlan, err := Build(Target{Agent: route.AgentCodex, Bin: "codex", Route: cRoute}, Access{SignIn: true}, []string{"OPENAI_API_KEY=stale"})
	if err != nil || envLookup(cPlan.Env, "OPENAI_API_KEY") != "" || slices.Contains(cPlan.Argv, `model_provider="claude-code"`) {
		t.Fatalf("codex native plan = argv %v env %v err %v", cPlan.Argv, cPlan.Env, err)
	}
	if !slices.Contains(cPlan.Argv, `model_reasoning_effort="high"`) {
		t.Fatalf("codex native missing effort flag: %v", cPlan.Argv)
	}

	// OpenCode config carries variants and #effort model ref.
	ocCfg, err := opencodeConfig("http://127.0.0.1:18765/p/dev/v1", "claude-sonnet-5-5", nil, route.EffortMedium, "")
	if err != nil || !strings.Contains(ocCfg, `"claude-code/claude-sonnet-5-5#medium"`) || !strings.Contains(ocCfg, `"reasoningEffort":"medium"`) {
		t.Fatalf("opencodeConfig = %s, err=%v", ocCfg, err)
	}
}

func TestCodexCopilotOpencodeOverlays(t *testing.T) {
	cPlan, err := Build(Target{
		Agent: route.AgentCodex, Bin: "codex", ScanGate: event.ScanGateOff,
	}, Access{}, nil)
	if err != nil || !slices.Contains(cPlan.Argv, `shell_environment_policy.set.SCAN_GATE="off"`) {
		t.Fatalf("codex scan-gate overlay = %v, err=%v", cPlan.Argv, err)
	}
	cpPlan, err := Build(Target{
		Agent: route.AgentCopilot, Bin: "copilot",
		CopilotFlags:     []string{"--deny-tool", "shell(sudo:*)"},
		CopilotDenyFlags: []string{"--deny-tool", "shell(sudo:*)"},
	}, Access{}, nil)
	if err != nil || !slices.Contains(cpPlan.Argv, "--deny-tool") || envLookup(cpPlan.Env, "CLAUDE_CODE_COPILOT_DENY_FLAGS") == "" {
		t.Fatalf("copilot overlay = argv:%v env:%v err=%v", cpPlan.Argv, cpPlan.Env, err)
	}
	ocPlan, err := Build(Target{
		Agent: route.AgentOpencode, Bin: "opencode",
		OpencodePermissions: `[{"action":"bash","resource":"sudo *","effect":"deny"}]`,
		Args:                []string{"--auto"},
	}, Access{}, nil)
	if err != nil || envLookup(ocPlan.Env, "OPENCODE_AUTO_APPROVE") != "1" ||
		!strings.Contains(envLookup(ocPlan.Env, "OPENCODE_CONFIG_CONTENT"), `"permissions"`) {
		t.Fatalf("opencode overlay = argv:%v env:%v err=%v", ocPlan.Argv, ocPlan.Env, err)
	}
}

func TestAgyGatewayModelAndGUIWiring(t *testing.T) {
	cases := map[string]string{
		"gemini-3-8-flash":                "gemini-3.8-flash",
		"system.ai.gemini-3-1-flash-lite": "gemini-3.1-flash-lite-preview",
		"databricks-gemini-3-flash":       "gemini-3-flash-preview",
		"gemini-3-1-pro":                  "gemini-3.1-pro-preview",
		"gemini-4-carbon":                 "gemini-4-carbon",
	}
	for in, want := range cases {
		if got := AgyGatewayModel(in); got != want {
			t.Errorf("AgyGatewayModel(%q) = %q, want %q", in, got, want)
		}
	}
	gwRoute := route.Resolved{
		Agent: route.AgentGemini, Provider: route.ProviderAIGateway, Profile: "gw-dev",
		Model: "gemini-4-carbon", Served: "system.ai.gemini-4-carbon", Wire: route.WireGemini,
		Effort: route.EffortHigh, ViaProxy: true,
	}
	plan, err := Build(Target{
		Agent: route.AgentGemini, GUI: "ide", Bin: "/Applications/Antigravity IDE.app/Contents/MacOS/Electron",
		Route: gwRoute, Models: []string{"gemini-3-8-flash", "gemini-3-1-flash-lite", "gemini-3-image"},
		VendorSettings: `{"agentMode":"auto"}`, Args: []string{"/tmp/proj"},
	}, Access{BaseURL: "http://127.0.0.1:18765", Token: "cct_test"}, []string{"AGY_LLM_GATEWAY_CA_CERT=/corp.pem"})
	if err != nil {
		t.Fatalf("Build ide: %v", err)
	}
	if !strings.HasPrefix(plan.Label, "gemini (ide) → ") {
		t.Fatalf("Label = %q, want gemini (ide) prefix", plan.Label)
	}
	if !slices.Equal(plan.Argv, []string{"/Applications/Antigravity IDE.app/Contents/MacOS/Electron", "/tmp/proj"}) {
		t.Fatalf("GUI Argv = %v, want no --model or --settings flags", plan.Argv)
	}
	wantModels := "gemini-4-carbon-high,gemini-3.8-flash-high,gemini-3.1-flash-lite-preview,gemini-4-carbon,gemini-3.8-flash"
	if got := envLookup(plan.Env, "AGY_LLM_GATEWAY_MODELS"); got != wantModels {
		t.Fatalf("AGY_LLM_GATEWAY_MODELS = %q, want %q", got, wantModels)
	}
	if got := envLookup(plan.Env, "AGY_LLM_GATEWAY_CA_CERT"); got != "" {
		t.Fatalf("AGY_LLM_GATEWAY_CA_CERT = %q, want unset", got)
	}
}

func TestEffortPassthroughAndMedium(t *testing.T) {
	medRoute := route.Resolved{
		Agent: route.AgentGemini, Provider: route.ProviderAIGateway, Profile: "gw-dev",
		Model: "gemini-4-carbon", Served: "system.ai.gemini-4-carbon", Wire: route.WireGemini,
		Effort: route.EffortMedium, ViaProxy: true,
	}
	medPlan, err := Build(Target{Agent: route.AgentGemini, GUI: "ide", Bin: "Electron", Route: medRoute}, Access{BaseURL: "http://127.0.0.1:18765", Token: "cct_test"}, nil)
	if err != nil || !strings.HasPrefix(envLookup(medPlan.Env, "AGY_LLM_GATEWAY_MODELS"), "gemini-4-carbon,") {
		t.Fatalf("medium AGY_LLM_GATEWAY_MODELS = %q, err=%v", envLookup(medPlan.Env, "AGY_LLM_GATEWAY_MODELS"), err)
	}
	// Passthrough --effort in Args overrides wiring --effort without duplicating it.
	clRoute := route.Resolved{Agent: route.AgentClaude, Provider: route.ProviderAnthropic, Profile: "ultra", Model: "claude-opus-5-5", Wire: route.WireAnthropic, Effort: route.EffortHigh}
	clPlan, err := Build(Target{Agent: route.AgentClaude, Bin: "claude", Route: clRoute, Args: []string{"--effort", "low"}}, Access{SignIn: true}, nil)
	if err != nil || slices.Equal(clPlan.Argv, []string{"claude", "--model", "claude-opus-5-5", "--effort", "high", "--effort", "low"}) || !slices.Contains(clPlan.Argv, "low") {
		t.Fatalf("claude passthrough effort Argv = %v, err=%v", clPlan.Argv, err)
	}
}

func TestCodexGUIWiringOmitsCLIFlags(t *testing.T) {
	dbxRoute := route.Resolved{
		Agent: route.AgentCodex, Provider: route.ProviderDatabricks, Profile: "dev",
		Model: "gpt-6-1-sol", Served: "databricks-gpt-6-1-sol", Wire: route.WireResponses,
		Effort: route.EffortHigh, ViaProxy: true,
	}
	for _, gui := range []string{"desktop", "ide", "vscode"} {
		plan, err := Build(Target{
			Agent: route.AgentCodex, GUI: gui, Bin: "/Applications/ChatGPT.app/Contents/MacOS/ChatGPT",
			Route: dbxRoute, CodexFlags: []string{"-c", "tui.animations=false"},
			CodexCatalog: "/tmp/catalog.json", HarnessEnv: []string{"RTK_WRAP=1"},
			ScanGate: event.ScanGateAuto, Args: []string{"/tmp/proj"},
		}, Access{BaseURL: "http://127.0.0.1:18765/p/dev", Token: "cct_codex"}, nil)
		if err != nil {
			t.Fatalf("Build codex %s: %v", gui, err)
		}
		if !strings.HasPrefix(plan.Label, "codex ("+gui+") → ") {
			t.Fatalf("Label = %q, want codex (%s) prefix", plan.Label, gui)
		}
		wantArgv := []string{"/Applications/ChatGPT.app/Contents/MacOS/ChatGPT", "/tmp/proj"}
		if !slices.Equal(plan.Argv, wantArgv) {
			t.Fatalf("%s Argv = %v, want %v", gui, plan.Argv, wantArgv)
		}
		if envLookup(plan.Env, "OPENAI_API_KEY") != "cct_codex" || envLookup(plan.Env, "CLAUDE_CODE_CODEX_MODEL_CATALOG") != "/tmp/catalog.json" {
			t.Fatalf("%s Env missing token or catalog: %v", gui, plan.Env)
		}
	}
	// Own-login GUI launch clears stale OPENAI_API_KEY and emits no CLI flags.
	ownPlan, err := Build(Target{
		Agent: route.AgentCodex, GUI: "desktop", Bin: "/Applications/ChatGPT.app/Contents/MacOS/ChatGPT",
		CodexFlags: []string{"-c", "tui.animations=false"}, HarnessEnv: []string{"RTK_WRAP=1"},
	}, Access{}, []string{"OPENAI_API_KEY=stale"})
	if err != nil || envLookup(ownPlan.Env, "OPENAI_API_KEY") != "" || len(ownPlan.Argv) != 1 {
		t.Fatalf("own-login codex desktop plan = argv %v env %v err %v", ownPlan.Argv, ownPlan.Env, err)
	}
}
