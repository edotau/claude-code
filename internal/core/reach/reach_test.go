package reach_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
)

func TestReachEnums(t *testing.T) {
	if !reach.AuthOAuth.Valid() || !reach.AuthNone.Valid() || reach.AuthKind("cmd").Valid() {
		t.Fatal("AuthKind.Valid mismatch")
	}
	if !reach.HealthOK.Valid() || !reach.HealthUnknown.Valid() || reach.LoginHealth("").Valid() {
		t.Fatal("LoginHealth.Valid mismatch")
	}
	if !reach.ExposureProxy.Valid() || !reach.ExposureRealCredential.Valid() || reach.Exposure("secret").Valid() {
		t.Fatal("Exposure.Valid mismatch")
	}
}

func TestInventoryLookupAndHasRoute(t *testing.T) {
	first := reach.ReachEntry{
		Agent:    route.AgentClaude,
		Provider: route.ProviderAnthropic,
		Profile:  "work",
		Model:    "claude-sonnet-4-6",
		Wire:     route.WireAnthropic,
		Runner:   route.RunnerCLI,
		Exposure: reach.ExposureProxy,
		Verified: false,
	}
	second := first
	second.Runner = route.RunnerPi
	second.Verified = true

	wantID := route.RouteID("claude@anthropic·work/claude-sonnet-4-6")
	if got := first.RouteID(); got != wantID {
		t.Fatalf("ReachEntry.RouteID() = %q, want %q", got, wantID)
	}

	inv := reach.Inventory{
		Schema: 1,
		Logins: map[route.LoginID]reach.LoginState{
			route.ProviderOpenAI.Login("personal"): {Health: reach.HealthOK},
		},
		Entries: []reach.ReachEntry{first, second},
	}

	got, ok := inv.Lookup(wantID)
	if !ok || got.Runner != route.RunnerCLI || got.Verified {
		t.Fatalf("Lookup should return first matching entry including unverified, got (%+v, %v)", got, ok)
	}
	if !inv.HasRoute(route.AgentClaude, route.ProviderAnthropic, "work", "claude-sonnet-4-6") {
		t.Fatal("HasRoute returned false for present entry")
	}
	if inv.HasRoute(route.AgentCodex, route.ProviderOpenAI, "personal", "gpt-5") {
		t.Fatal("HasRoute must not synthesize routes from Logins alone")
	}
	if inv.HasRoute(route.AgentID("bad"), route.ProviderAnthropic, "work", "claude-sonnet-4-6") {
		t.Fatal("HasRoute accepted invalid agent")
	}
	if _, ok := inv.Lookup(route.RouteID("not-a-route")); ok {
		t.Fatal("Lookup accepted invalid RouteID")
	}
}
