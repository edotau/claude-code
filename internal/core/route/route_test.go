package route_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
)

func TestIDConstructorsAndValidation(t *testing.T) {
	login := route.ProviderDatabricks.Login("team_1.dev-a")
	if !login.Valid() || login.Provider() != route.ProviderDatabricks || login.Profile() != "team_1.dev-a" {
		t.Fatalf("LoginID = %q (valid=%v)", login, login.Valid())
	}
	for _, badProfile := range []route.ProfileID{"", ".", "..", "a/b", "a·b", "bad space"} {
		if badProfile.Valid() {
			t.Errorf("ProfileID(%q) should be invalid", badProfile)
		}
	}

	rt := login.Route(route.AgentClaude, "meta/llama-3.3")
	if !rt.Valid() || rt.Agent() != route.AgentClaude || rt.Login() != login || rt.Model() != "meta/llama-3.3" {
		t.Fatalf("RouteID round-trip failed: %q", rt)
	}

	for _, badModel := range []route.ModelID{"", "anthropic/claude", "claude[1m]", "a:b", "a@b", "meta//llama", "meta/../x", "bad model"} {
		if badModel.Valid() {
			t.Errorf("ModelID(%q) should be invalid", badModel)
		}
	}
	if route.AgentID("pi").Valid() || route.ProviderID("custom").Valid() {
		t.Fatal("non-canonical agent/provider accepted")
	}
}

func TestOverlayAndRunnerValidation(t *testing.T) {
	if route.RunnerAuto.Valid() || !route.RunnerPi.Valid() {
		t.Fatal("RunnerAuto must not be a valid concrete Runner")
	}

	if !(route.Overlay{}).Valid() {
		t.Fatal("empty Overlay should be valid")
	}
	valid := route.Overlay{
		Agent:    route.AgentCodex,
		Provider: route.ProviderOpenAI,
		Profile:  "work",
		Model:    "gpt-5",
		Runner:   route.RunnerAuto,
		Tier:     route.TierDeep,
		Effort:   route.EffortHigh,
		Pool:     route.PoolAuto,
		Fallback: route.FallbackPin,
	}
	if !valid.Valid() {
		t.Fatal("valid Overlay with RunnerAuto rejected")
	}
	bad := valid
	bad.Model = "openai/gpt-5"
	if bad.Valid() {
		t.Fatal("Overlay with provider-prefixed Model should be invalid")
	}
}

func TestResolvedAndRoutePlan(t *testing.T) {
	res := route.Resolved{
		Agent:    route.AgentGemini,
		Provider: route.ProviderGoogle,
		Profile:  "default",
		Login:    route.ProviderGoogle.Login("default"),
		Model:    "gemini-2.5-pro",
		Wire:     route.WireGemini,
		Runner:   route.RunnerCLI,
		Surface:  route.SurfaceProxy,
		ViaProxy: true,
	}
	if !res.Valid() || res.ID() != "gemini@google·default/gemini-2.5-pro" {
		t.Fatalf("Resolved = (valid=%v id=%q)", res.Valid(), res.ID())
	}

	both := res
	both.Direct = true
	if both.Valid() {
		t.Fatal("Resolved cannot be both ViaProxy and Direct")
	}
	mismatch := res
	mismatch.Login = route.ProviderOpenAI.Login("default")
	if mismatch.Valid() {
		t.Fatal("Resolved with mismatched Login should be invalid")
	}

	if _, ok := (route.RoutePlan{}).Primary(); ok {
		t.Fatal("empty RoutePlan should have no Primary hop")
	}
	plan := route.RoutePlan{Hops: []route.Hop{{N: 1, Route: res, Role: route.HopLead}}}
	hop, ok := plan.Primary()
	if !ok || hop.N != 1 || hop.Role != route.HopLead {
		t.Fatalf("Primary = (%+v, %v)", hop, ok)
	}
}
