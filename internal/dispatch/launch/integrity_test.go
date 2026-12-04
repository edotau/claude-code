package launch

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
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
