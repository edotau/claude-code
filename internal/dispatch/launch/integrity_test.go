package launch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/driver/pi"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/proxy/daemon"
	"github.com/edotau/claude-code/internal/proxy/ladder"
)

type stubMinter struct{ token string }

func (m stubMinter) Mint(auth.SessionClaims) (string, error) { return m.token, nil }

type stubAcquirer struct{ token auth.Token }

func (a stubAcquirer) Acquire(context.Context, registry.ProviderSpec, registry.ProfileSpec) (auth.Token, error) {
	return a.token, nil
}

func TestBuildRoutedAndOwnLogin(t *testing.T) {
	parent := []string{
		"PATH=/usr/bin", "ANTHROPIC_API_KEY=stale-val", "CLAUDE_CODE_OAUTH_TOKEN=stale-oauth",
		"ANTHROPIC_BASE_URL=http://127.0.0.1:9999",
	}
	routed := Target{
		Agent: route.AgentClaude, Bin: VendorBin(route.AgentClaude), Args: []string{"--print"},
		Route: route.Resolved{
			Agent: route.AgentClaude, Provider: route.ProviderAnthropic, Profile: "work",
			Model: "fixture-sonnet", Wire: route.WireAnthropic, ViaProxy: true,
		},
	}
	plan, err := Build(routed, Access{BaseURL: "http://127.0.0.1:18080/p/work", Token: "opaque-fixture-token-alpha"}, parent)
	if err != nil {
		t.Fatalf("Build routed: %v", err)
	}
	if !slices.Contains(plan.Env, "ANTHROPIC_AUTH_TOKEN=opaque-fixture-token-alpha") {
		t.Fatalf("routed env missing bearer token: %v", plan.Env)
	}
	if slices.ContainsFunc(plan.Env, func(kv string) bool { return strings.HasPrefix(kv, "ANTHROPIC_API_KEY=") }) {
		t.Fatalf("routed proxy env leaked parent ANTHROPIC_API_KEY: %v", plan.Env)
	}
	if want := []string{"claude", "--model", "fixture-sonnet", "--print"}; !slices.Equal(plan.Argv, want) {
		t.Fatalf("Argv = %v, want %v", plan.Argv, want)
	}
	// Own-login launches must strip stale routed variables so parent shells cannot hijack them.
	own, err := Build(Target{Agent: route.AgentClaude, Bin: "claude", Model: "fixture-model"}, Access{}, parent)
	if err != nil {
		t.Fatalf("Build own-login: %v", err)
	}
	if slices.ContainsFunc(own.Env, func(kv string) bool { return strings.HasPrefix(kv, "ANTHROPIC_BASE_URL=") }) {
		t.Fatalf("own-login env leaked ANTHROPIC_BASE_URL: %v", own.Env)
	}
	if !strings.Contains(own.Label, "own-login/fixture-model") {
		t.Fatalf("own-login Label = %q, want own-login marker", own.Label)
	}
	codexRoute := route.Resolved{Agent: route.AgentCodex, Provider: route.ProviderOpenAI, Wire: route.WireResponses, ViaProxy: true}
	if got := AgentEndpoint(codexRoute, Access{BaseURL: "http://127.0.0.1:18080/p/x/"}); got != "http://127.0.0.1:18080/p/x/v1" {
		t.Fatalf("AgentEndpoint(codex proxy) = %q, want /v1 suffix", got)
	}
	if _, err := Build(Target{Agent: "unknown", Route: codexRoute}, Access{}, nil); err == nil {
		t.Fatal("Build with unknown agent succeeded, want error")
	}
}

func TestFindProfileAndResolve(t *testing.T) {
	const fixture = `{"schema":1,"providers":[
		{"id":"anthropic","wire":"anthropic","base_url":"https://devhost/anthropic","auth":"key",
		 "profiles":{"solo":{},"shared":{}}},
		{"id":"openai","wire":"responses","base_url":"https://devhost/openai","auth":"key",
		 "profiles":{"shared":{}}}
	]}`
	reg, err := registry.Load([]byte(fixture), nil)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	if prov, err := FindProfile(reg, "", "solo"); err != nil || prov != route.ProviderAnthropic {
		t.Fatalf("FindProfile(solo) = (%q, %v), want anthropic", prov, err)
	}
	if _, err := FindProfile(reg, "", "shared"); err == nil {
		t.Fatal("FindProfile(shared) without provider succeeded, want ambiguity error")
	}
	if prov, err := FindProfile(reg, route.ProviderOpenAI, "shared"); err != nil || prov != route.ProviderOpenAI {
		t.Fatalf("FindProfile(openai, shared) = (%q, %v), want openai", prov, err)
	}
	if _, err := FindProfile(reg, "", "missing"); err == nil {
		t.Fatal("FindProfile(missing) succeeded, want error")
	}
	direct := route.Resolved{Provider: route.ProviderAnthropic, Profile: "solo", Login: "anthropic·solo", Wire: route.WireAnthropic}
	acc, err := Resolve(context.Background(), direct, Sources{
		Registry: reg, Acquirer: stubAcquirer{token: auth.Token{Value: "opaque-fixture-direct-val"}},
	})
	if err != nil || acc.BaseURL != "https://devhost/anthropic" || acc.Token != "opaque-fixture-direct-val" {
		t.Fatalf("Resolve direct = (%+v, %v), want devhost endpoint and stub token", acc, err)
	}
	proxied := route.Resolved{Agent: route.AgentClaude, Profile: "solo", ViaProxy: true}
	if _, err := Resolve(context.Background(), proxied, Sources{Minter: stubMinter{token: "opaque-mint"}}); err == nil {
		t.Fatal("Resolve via proxy with empty ProxyRoot succeeded, want error")
	}
	pAcc, err := Resolve(context.Background(), proxied, Sources{
		ProxyRoot: "127.0.0.1:18080/", Minter: stubMinter{token: "opaque-mint-token"},
	})
	if err != nil || pAcc.BaseURL != "http://127.0.0.1:18080/p/solo" || pAcc.Token != "opaque-mint-token" {
		t.Fatalf("Resolve proxied = (%+v, %v), want normalized proxy base and minted token", pAcc, err)
	}
}

type daemonTestPlanner struct{ last daemon.PlanInput }

func (p *daemonTestPlanner) Plan(_ context.Context, in daemon.PlanInput) (route.RoutePlan, error) {
	p.last = in
	return route.RoutePlan{}, nil
}

type daemonTestWalker struct{}

func (daemonTestWalker) Serve(_ context.Context, _ ladder.Call, rw http.ResponseWriter) ladder.Result {
	rw.WriteHeader(http.StatusOK)
	return ladder.Result{}
}

type daemonTestSessions struct{}

func (daemonTestSessions) Validate(string) (auth.SessionClaims, error) {
	return auth.SessionClaims{}, nil
}
func (daemonTestSessions) Count() int { return 1 }

func startTestDaemon(t *testing.T, planner *daemonTestPlanner) string {
	t.Helper()
	srv, err := daemon.New(daemon.Config{
		Addr: "127.0.0.1:0", Walker: daemonTestWalker{}, Planner: planner, Sessions: daemonTestSessions{},
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	if err := srv.Listen(context.Background()); err != nil {
		t.Fatalf("daemon.Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.Serve(ctx); close(done) }() // Serve ends with the cancel below; its error says only that
	t.Cleanup(func() { cancel(); <-done })
	// Poll /healthz so tests never race Serve's transition to ServerUp.
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		resp, err := http.Get("http://" + srv.Addr() + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return srv.Addr()
			}
		}
	}
	t.Fatalf("test daemon on %s did not become healthy", srv.Addr())
	return ""
}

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
}

func TestDriverProxyRoutesAcceptedByDaemon(t *testing.T) {
	planner := &daemonTestPlanner{}
	addr := startTestDaemon(t, planner)
	access := Access{BaseURL: ProxyBase(addr, "prod"), Token: "cct_fixture"}
	client := &http.Client{}
	post := func(name, rawURL string, wantWire route.Wire) {
		t.Helper()
		u, err := url.Parse(rawURL)
		if err != nil {
			t.Fatalf("%s: bad URL %q: %v", name, rawURL, err)
		}
		req, _ := http.NewRequest(http.MethodPost, u.String(), strings.NewReader(`{"model":"m"}`))
		req.Header.Set("Authorization", "Bearer "+access.Token)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s: POST %s: %v", name, rawURL, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || planner.last.Profile != "prod" || planner.last.Wire != wantWire {
			t.Fatalf("%s: POST %s = %d (profile=%q wire=%q), want 200 (prod, %q)",
				name, rawURL, resp.StatusCode, planner.last.Profile, planner.last.Wire, wantWire)
		}
	}
	checkLaunchDrivers(t, access, post)
	checkPiDrivers(t, access, post)
}

func checkLaunchDrivers(t *testing.T, access Access, post func(name, rawURL string, wantWire route.Wire)) {
	t.Helper()
	cases := []struct {
		name     string
		route    route.Resolved
		suffix   string
		wantWire route.Wire
		extract  func(Plan) string
	}{
		{"claude", route.Resolved{Agent: route.AgentClaude, Provider: route.ProviderDatabricks, Profile: "prod", Model: "claude-opus-5-5", Wire: route.WireAnthropic, ViaProxy: true},
			"/v1/messages", route.WireAnthropic, func(p Plan) string { return envLookup(p.Env, "ANTHROPIC_BASE_URL") }},
		{"codex", route.Resolved{Agent: route.AgentCodex, Provider: route.ProviderDatabricks, Profile: "prod", Model: "gpt-6-astra", Wire: route.WireResponses, ViaProxy: true},
			"/responses", route.WireResponses, codexBaseFromPlan},
		{"copilot", route.Resolved{Agent: route.AgentCopilot, Provider: route.ProviderDatabricks, Profile: "prod", Model: "claude-sonnet-5-5", Wire: route.WireAnthropic, ViaProxy: true},
			"/chat/completions", route.WireOpenAI, func(p Plan) string { return envLookup(p.Env, "COPILOT_PROVIDER_BASE_URL") }},
		{"gemini-genai", route.Resolved{Agent: route.AgentGemini, Provider: route.ProviderDatabricks, Profile: "prod", Model: "gemini-4-argon", Wire: route.WireGemini, ViaProxy: true},
			"/v1beta/models/gemini-4-argon:streamGenerateContent", route.WireGemini, func(p Plan) string { return envLookup(p.Env, "AGY_LLM_GATEWAY_URL") }},
		{"gemini-openai", route.Resolved{Agent: route.AgentGemini, Provider: route.ProviderDatabricks, Profile: "prod", Model: "gpt-6-astra", Wire: route.WireResponses, ViaProxy: true},
			"/v1/chat/completions", route.WireOpenAI, func(p Plan) string { return envLookup(p.Env, "AGY_LLM_GATEWAY_URL") }},
		{"opencode", route.Resolved{Agent: route.AgentOpencode, Provider: route.ProviderDatabricks, Profile: "prod", Model: "claude-sonnet-5-5", Wire: route.WireAnthropic, ViaProxy: true},
			"/chat/completions", route.WireOpenAI, opencodeBaseFromPlan},
	}
	for _, tc := range cases {
		plan, err := Build(Target{Agent: tc.route.Agent, Route: tc.route, Bin: VendorBin(tc.route.Agent)}, access, nil)
		if err != nil {
			t.Fatalf("%s: Build: %v", tc.name, err)
		}
		post(tc.name, tc.extract(plan)+tc.suffix, tc.wantWire)
	}
}

func checkPiDrivers(t *testing.T, access Access, post func(name, rawURL string, wantWire route.Wire)) {
	t.Helper()
	wires := []struct {
		wire   route.Wire
		suffix string
	}{
		{route.WireAnthropic, "/v1/messages"},
		{route.WireOpenAI, "/chat/completions"},
		{route.WireResponses, "/responses"},
		{route.WireGemini, "/models/gemini-4-argon:streamGenerateContent"},
	}
	for _, tc := range wires {
		r := route.Resolved{Agent: route.AgentClaude, Runner: route.RunnerPi, Provider: route.ProviderDatabricks, Profile: "prod", Model: "m", Wire: tc.wire, ViaProxy: true}
		raw, err := pi.BuildPoolModelsJSON("PI_POOL_TOKEN", []pi.PoolProviderSpec{{
			Wire: tc.wire, Profile: "prod", BaseURL: AgentEndpoint(r, access), Models: []string{"m"},
		}})
		if err != nil {
			t.Fatalf("pi %s: BuildPoolModelsJSON: %v", tc.wire, err)
		}
		var doc map[string]map[string]map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("pi %s: unmarshal: %v", tc.wire, err)
		}
		base, _ := doc["providers"][pi.PoolProviderName(tc.wire, "prod")]["baseUrl"].(string)
		post("pi-"+string(tc.wire), base+tc.suffix, tc.wire)
	}
}

func codexBaseFromPlan(p Plan) string {
	prefix := "model_providers." + ProxyProvider + ".base_url="
	for _, arg := range p.Argv {
		if raw, ok := strings.CutPrefix(arg, prefix); ok {
			if unq, err := strconv.Unquote(raw); err == nil {
				return unq
			}
		}
	}
	return ""
}

func opencodeBaseFromPlan(p Plan) string {
	var doc struct {
		Provider map[string]struct {
			Options struct {
				BaseURL string `json:"baseURL"`
			} `json:"options"`
		} `json:"provider"`
	}
	_ = json.Unmarshal([]byte(envLookup(p.Env, "OPENCODE_CONFIG_CONTENT")), &doc)
	return doc.Provider[ProxyProvider].Options.BaseURL
}
