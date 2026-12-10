package gateway

import (
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
)

func TestDirectEligible(t *testing.T) {
	anthropic := registry.ProviderSpec{ID: route.ProviderAnthropic, Surface: route.SurfaceDirect}
	github := registry.ProviderSpec{ID: route.ProviderGitHub, Surface: route.SurfaceCLI}
	databricks := registry.ProviderSpec{ID: route.ProviderDatabricks, Surface: route.SurfaceServing}

	ultra := registry.ProfileSpec{ID: "ultra", Auth: reach.AuthCLI}
	apiKey := registry.ProfileSpec{ID: "api", Auth: reach.AuthKey}
	ghProf := registry.ProfileSpec{ID: "aueric_boehcp", Auth: reach.AuthCLI}
	dbxProf := registry.ProfileSpec{ID: "dev", Auth: reach.AuthOAuth}

	cases := []struct {
		name   string
		spec   registry.ProviderSpec
		prof   registry.ProfileSpec
		agent  route.AgentID
		runner route.Runner
		wire   route.Wire
		want   bool
	}{
		{"ultra cli direct", anthropic, ultra, route.AgentClaude, route.RunnerCLI, route.WireAnthropic, true},
		{"ultra pi proxied", anthropic, ultra, route.AgentClaude, route.RunnerPi, route.WireAnthropic, false},
		{"anthropic api pi direct", anthropic, apiKey, route.AgentClaude, route.RunnerPi, route.WireAnthropic, true},
		{"opencode serve on anthropic proxied", anthropic, apiKey, route.AgentOpencode, route.RunnerServe, route.WireAnthropic, false},
		{"opencode pi on anthropic direct", anthropic, apiKey, route.AgentOpencode, route.RunnerPi, route.WireAnthropic, true},
		{"github sdk proxied", github, ghProf, route.AgentCopilot, route.RunnerSDK, route.WireOpenAI, false},
		{"github pi proxied", github, ghProf, route.AgentCopilot, route.RunnerPi, route.WireOpenAI, false},
		{"databricks pi proxied", databricks, dbxProf, route.AgentClaude, route.RunnerPi, route.WireAnthropic, false},
	}
	for _, tc := range cases {
		if got := directEligible(tc.spec, tc.prof, tc.agent, tc.runner, tc.wire); got != tc.want {
			t.Errorf("%s: directEligible = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestRunnersFor(t *testing.T) {
	cases := []struct {
		agent    route.AgentID
		provider route.ProviderID
		want     []route.Runner
	}{
		{route.AgentCopilot, route.ProviderGitHub, []route.Runner{route.RunnerSDK, route.RunnerCLI, route.RunnerPi}},
		{route.AgentCopilot, route.ProviderDatabricks, []route.Runner{route.RunnerSDK, route.RunnerCLI, route.RunnerPi}},
		{route.AgentOpencode, route.ProviderGitHub, []route.Runner{route.RunnerServe, route.RunnerCLI, route.RunnerPi}},
		{route.AgentClaude, route.ProviderAnthropic, []route.Runner{route.RunnerCLI, route.RunnerPi}},
		{route.AgentCodex, route.ProviderDatabricks, []route.Runner{route.RunnerCLI, route.RunnerPi}},
		{route.AgentGemini, route.ProviderGoogle, []route.Runner{route.RunnerCLI, route.RunnerPi}},
	}
	for _, tc := range cases {
		if got := runnersFor(tc.agent, tc.provider); !slices.Equal(got, tc.want) {
			t.Errorf("runnersFor(%s, %s) = %v, want %v", tc.agent, tc.provider, got, tc.want)
		}
	}
}

func TestAppendAgentCellsGitHubAndUltra(t *testing.T) {
	cat, err := models.NewCatalog(nil)
	if err != nil {
		t.Fatalf("NewCatalog: %v", err)
	}
	ghSpec := registry.ProviderSpec{ID: route.ProviderGitHub, Surface: route.SurfaceCLI}
	ghProf := registry.ProfileSpec{ID: "aueric_boehcp", Provider: route.ProviderGitHub, Auth: reach.AuthCLI}
	ghWires := []wireGroup{{wire: route.WireOpenAI, models: []route.ModelID{"claude-sonnet-5-5"}}}

	cells := appendAgentCells(nil, ghSpec, ghProf, ghProf.Login(), route.AgentCopilot, ghWires, cat, true, false)
	var sawPi bool
	for _, c := range cells {
		if c.Runner == route.RunnerPi {
			sawPi = true
			if c.Direct {
				t.Fatalf("copilot@github pi cell Direct = true, want false")
			}
		}
	}
	if !sawPi {
		t.Fatalf("copilot@github cells missing pi runner: %+v", cells)
	}

	anthSpec := registry.ProviderSpec{ID: route.ProviderAnthropic, Surface: route.SurfaceDirect}
	ultraProf := registry.ProfileSpec{
		ID: "ultra", Provider: route.ProviderAnthropic, Auth: reach.AuthCLI,
		Agents: []route.AgentID{route.AgentClaude}, Runners: []route.Runner{route.RunnerCLI},
	}
	anthWires := []wireGroup{{wire: route.WireAnthropic, models: []route.ModelID{"claude-sonnet-5-5"}}}

	unasked := appendAgentCells(nil, anthSpec, ultraProf, ultraProf.Login(), route.AgentClaude, anthWires, cat, false, false)
	if len(unasked) != 1 || unasked[0].Runner != route.RunnerCLI || !unasked[0].Direct {
		t.Fatalf("unasked ultra cells = %+v, want single direct cli cell", unasked)
	}
	asked := appendAgentCells(nil, anthSpec, ultraProf, ultraProf.Login(), route.AgentClaude, anthWires, cat, false, true)
	var sawAskedPi bool
	for _, c := range asked {
		if c.Runner == route.RunnerPi {
			sawAskedPi = true
			if c.Direct {
				t.Fatalf("asked ultra pi cell Direct = true, want false")
			}
		}
	}
	if !sawAskedPi {
		t.Fatalf("asked ultra cells missing pi runner: %+v", asked)
	}
}

func TestDirectEligibleForForceDirect(t *testing.T) {
	viaProxyTrue := true
	anthropic := registry.ProviderSpec{ID: route.ProviderAnthropic, Surface: route.SurfaceDirect}
	databricks := registry.ProviderSpec{ID: route.ProviderDatabricks, Surface: route.SurfaceServing}

	apiViaProxy := registry.ProfileSpec{
		ID: "api", Auth: reach.AuthKey,
		AgentBindings: map[route.AgentID]route.AgentBindingSpec{
			route.AgentClaude: {Agent: route.AgentClaude, ViaProxy: &viaProxyTrue},
		},
	}
	ultraCLI := registry.ProfileSpec{ID: "ultra", Auth: reach.AuthCLI}
	dbxProf := registry.ProfileSpec{ID: "dev", Auth: reach.AuthOAuth}

	if directEligible(anthropic, apiViaProxy, route.AgentClaude, route.RunnerCLI, route.WireAnthropic) {
		t.Fatal("default directEligible should honor via_proxy=true")
	}
	if !directEligibleFor(anthropic, apiViaProxy, route.AgentClaude, route.RunnerCLI, route.WireAnthropic, true) {
		t.Fatal("forceDirect should override via_proxy=true on anthropic·api")
	}
	if !directEligibleFor(databricks, dbxProf, route.AgentClaude, route.RunnerCLI, route.WireAnthropic, true) {
		t.Fatal("forceDirect should allow direct claude on databricks serving surface")
	}
	if directEligibleFor(anthropic, ultraCLI, route.AgentClaude, route.RunnerPi, route.WireAnthropic, true) {
		t.Fatal("forceDirect must stay false for pi on auth.kind=cli")
	}
}

func TestResolveFlagsNormalize(t *testing.T) {
	rf := ResolveFlags{Model: "claude-opus-5-5[1m]", Account: "@edotau", OAuth: true}
	if err := rf.normalize(); err != nil {
		t.Fatalf("normalize valid flags: %v", err)
	}
	if rf.Model != "claude-opus-5-5" || rf.Account != "edotau" || rf.Auth != "oauth" {
		t.Fatalf("normalized = (%q, %q, %q), want (claude-opus-5-5, edotau, oauth)", rf.Model, rf.Account, rf.Auth)
	}
	conflict := ResolveFlags{OAuth: true, APIKey: true}
	if err := conflict.normalize(); err == nil {
		t.Fatal("normalize(--oauth --apikey) = nil, want error")
	}
}
