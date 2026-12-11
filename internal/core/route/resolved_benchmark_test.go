package route_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
)

var (
	benchNaming = route.ModelNamingSpec{
		ServedTemplate:   "system.ai.{model}",
		VersionSeparator: ".",
	}
	benchResolved = route.Resolved{
		Agent:        route.AgentClaude,
		Provider:     route.ProviderAIGateway,
		Profile:      "gw-prod",
		Login:        "ai-gateway·gw-prod",
		Model:        "claude-sonnet-4-6",
		Served:       "system.ai.claude-sonnet-4.6",
		CLIModel:     "system.ai.claude-sonnet-4.6",
		Wire:         route.WireAnthropic,
		Runner:       route.RunnerCLI,
		Surface:      route.SurfaceGateway,
		Tier:         route.TierStandard,
		Effort:       route.EffortHigh,
		Endpoint:     "http://127.0.0.1:18765/p/gw-prod",
		ViaProxy:     true,
		Exposure:     "proxy",
		EndpointSpec: &route.EndpointSpec{Host: "example.cloud.databricks.com", BaseURL: "https://{host}/ai-gateway"},
		AuthSpec:     &route.AuthSpec{Kind: "oauth", Header: "Authorization", Prefix: "Bearer"},
	}
	benchOverlay = route.Overlay{
		Agent: route.AgentClaude,
		Tier:  route.TierStandard,
	}
	benchRouteID = route.RouteID("claude@ai-gateway·gw-prod/claude-sonnet-4-6")
)

func BenchmarkResolvedValidAndComplete(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if !benchResolved.Valid() {
			b.Fatal("expected valid")
		}
		if err := benchResolved.Complete(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkOverlayValidAndMerge(b *testing.B) {
	delta := route.Overlay{Effort: route.EffortHigh}
	b.ReportAllocs()
	for b.Loop() {
		if !benchOverlay.Valid() {
			b.Fatal("expected valid")
		}
		m := benchOverlay.Merge(delta)
		if m.Effort != route.EffortHigh {
			b.Fatal("merge failed")
		}
	}
}

func BenchmarkModelNamingFormatAndParse(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		served := benchNaming.FormatServed("claude-sonnet-4-6")
		plain := benchNaming.ParseCatalog(served)
		if plain != "claude-sonnet-4-6" {
			b.Fatalf("got %q", plain)
		}
	}
}

func BenchmarkRouteIDValid(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if !benchRouteID.Valid() {
			b.Fatal("invalid route id")
		}
	}
}
