package pi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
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
	}, "GEMINI_API_KEY")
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
	if _, err := modelsJSON(route.Resolved{Wire: "unknown", Endpoint: "https://devhost"}, ""); err == nil {
		t.Fatal("modelsJSON with unknown wire succeeded, want error")
	}
	if got := keyEnvName("", []string{"PATH=/bin", "CUSTOM_AUTH_TOKEN=opaque-val"}); got != "CUSTOM_AUTH_TOKEN" {
		t.Fatalf("keyEnvName = %q, want CUSTOM_AUTH_TOKEN", got)
	}
	argv := d.buildArgv(subagents.LaunchSpec{
		Route: route.Resolved{Model: "fixture-m", Effort: route.EffortLow}, SessionID: "s1",
		Abilities: []subagents.AbilityPlan{{Ability: subagents.AbilityCodeOnly, Used: subagents.ViaHarness}},
	})
	for _, want := range []string{"--mode", "rpc", "--model", "fixture-m", "--thinking", "low", "--session-id", "s1", "-e", "/ext/code.ts", "--no-builtin-tools"} {
		if !slices.Contains(argv, want) {
			t.Fatalf("buildArgv missing %q: %v", want, argv)
		}
	}
}

func TestStreamStateAndVerdicts(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	st := newState()
	lines := []string{
		`not json diagnostics`,
		`{"type":"session","id":"sess-7"}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"plan"}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"ok"}}`,
		`{"type":"tool_execution_start","toolCallId":"tc1","toolName":"bash","args":{"cmd":"ls"}}`,
		`{"type":"tool_execution_end","toolCallId":"tc1","toolName":"bash","isError":false}`,
		`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","usage":{"input":40,"output":12,"cacheRead":5}}}`,
		`{"type":"agent_settled","aborted":false}`,
	}
	for _, l := range lines {
		st.handle([]byte(l), now)
	}
	stat, kind, msg := st.verdict()
	if stat != status.DispatchOK || kind != "" || msg != "" || st.text.String() != "ok" {
		t.Fatalf("verdict = (%q, %q, %q) text=%q, want OK/ok", stat, kind, msg, st.text.String())
	}
	if st.usage.InputTokens != 40 || st.usage.OutputTokens != 12 || st.usage.CacheReadTokens != 5 {
		t.Fatalf("usage = %+v, want 40/12/5", st.usage)
	}
	// Rejected prompts and provider error stop reasons must fail with classified error kinds.
	bad := newState()
	bad.handle([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"429 rate limit exceeded"}}`), now)
	bad.handle([]byte(`{"type":"agent_settled","aborted":false}`), now)
	if bStat, bKind, _ := bad.verdict(); bStat != status.DispatchFailed || bKind != status.ErrRateLimit {
		t.Fatalf("error verdict = (%q, %q), want failed/rate_limit", bStat, bKind)
	}
}

func TestWaitHealthyAndStartSetupErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	if err := waitHealthy(context.Background(), srv.URL+"/v1", 0); err != nil {
		t.Fatalf("waitHealthy on local server: %v", err)
	}
	if err := waitHealthy(context.Background(), "not-a-url", 0); err == nil {
		t.Fatal("waitHealthy on invalid URL succeeded, want error")
	}

	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	d, err := New(route.AgentClaude, "/nonexistent/pi", Options{HealthWait: 0})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := d.Start(context.Background(), subagents.LaunchSpec{Route: route.Resolved{Wire: "bogus"}}); err == nil {
		t.Fatal("Start with unknown wire succeeded, want setup error")
	}
	h, err := d.Start(context.Background(), subagents.LaunchSpec{
		Route: route.Resolved{Wire: route.WireAnthropic, Endpoint: deadURL, Model: "fixture-m"},
	})
	if err != nil {
		t.Fatalf("Start with unreachable endpoint returned error %v, want pre-failed handle", err)
	}
	defer func() { _ = h.Close() }()
	comp, err := h.Wait(context.Background())
	if err != nil || comp.Status != status.DispatchFailed || comp.ErrorKind != status.ErrTransient || !strings.Contains(comp.Error, "did not answer") {
		t.Fatalf("failed handle Wait = (%+v, %v), want DispatchFailed/ErrTransient", comp, err)
	}
}

func TestNormalizeEndpointPreventsDoubledSegments(t *testing.T) {
	cases := []struct {
		wire     route.Wire
		endpoint string
		want     string
	}{
		{route.WireGemini, "http://127.0.0.1:18765/p/prod", "http://127.0.0.1:18765/p/prod/v1beta"},
		{route.WireGemini, "https://host/serving-endpoints/gemini/v1beta/", "https://host/serving-endpoints/gemini/v1beta"},
		{route.WireResponses, "http://127.0.0.1:18765/p/prod/v1/responses", "http://127.0.0.1:18765/p/prod/v1"},
		{route.WireOpenAI, "http://127.0.0.1:18765/p/prod/v1/chat/completions", "http://127.0.0.1:18765/p/prod/v1"},
		{route.WireAnthropic, "http://127.0.0.1:18765/p/prod/v1/messages", "http://127.0.0.1:18765/p/prod"},
	}
	for _, tc := range cases {
		if got := normalizeEndpoint(tc.wire, tc.endpoint); got != tc.want {
			t.Errorf("normalizeEndpoint(%q, %q) = %q, want %q", tc.wire, tc.endpoint, got, tc.want)
		}
	}
	raw, err := BuildPoolModelsJSON("PI_POOL_TOKEN", []PoolProviderSpec{
		{Wire: route.WireGemini, Profile: "prod", BaseURL: "http://127.0.0.1:18765/p/prod/v1beta", Models: []string{"gemini-4-argon"}},
		{Wire: route.WireResponses, Profile: "prod", BaseURL: "http://127.0.0.1:18765/p/prod/v1/responses", Models: []string{"gpt-6-astra"}},
	})
	if err != nil {
		t.Fatalf("BuildPoolModelsJSON: %v", err)
	}
	var doc map[string]map[string]map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal pool models: %v", err)
	}
	if got := doc["providers"][PoolProviderName(route.WireGemini, "prod")]["baseUrl"]; got != "http://127.0.0.1:18765/p/prod/v1beta" {
		t.Fatalf("gemini pool baseUrl = %v, want single /v1beta", got)
	}
	if got := doc["providers"][PoolProviderName(route.WireResponses, "prod")]["baseUrl"]; got != "http://127.0.0.1:18765/p/prod/v1" {
		t.Fatalf("responses pool baseUrl = %v, want /v1 without /responses", got)
	}
}
