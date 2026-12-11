package gateway

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/proxy/daemon"
)

func benchPlanInput() daemon.PlanInput {
	return daemon.PlanInput{
		Wire:    route.WireAnthropic,
		Model:   route.ModelID("claude-sonnet-5-5"),
		Profile: route.ProfileID("digitalbtd-digitalbtd-user-prod"),
		Claims: auth.SessionClaims{
			Agent: route.AgentClaude,
			Nonce: "bench-nonce",
			Profiles: []route.ProfileID{
				"dev", "qa", "prod",
				"digitalbtd-digitalbtd-user-dev",
				"digitalbtd-digitalbtd-user-qa",
				"digitalbtd-digitalbtd-user-prod",
			},
		},
	}
}

func benchAIGatewayPlanInput() daemon.PlanInput {
	return daemon.PlanInput{
		Wire:  route.WireAnthropic,
		Model: route.ModelID("claude-fable-5-2"),
		Claims: auth.SessionClaims{
			Agent: route.AgentClaude,
			Nonce: "bench-gw-nonce",
			Profiles: []route.ProfileID{
				"gw-dev", "gw-qa", "gw-prod",
				"gw-digitalbtd-digitalbtd-user-dev",
				"gw-digitalbtd-digitalbtd-user-qa",
				"gw-digitalbtd-digitalbtd-user-prod",
			},
		},
	}
}

func BenchmarkProxyPlannerUncached(b *testing.B) {
	ctx := context.Background()
	planner := proxyPlanner{}
	in := benchPlanInput()
	if _, err := planner.Plan(ctx, in); err != nil {
		b.Skipf("live vault/route unavailable: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := planner.Plan(ctx, in); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkProxyPlannerCached(b *testing.B) {
	ctx := context.Background()
	planner := proxyPlanner{cache: newProxyPlanCache()}
	in := benchPlanInput()
	if _, err := planner.Plan(ctx, in); err != nil {
		b.Skipf("live vault/route unavailable: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := planner.Plan(ctx, in); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkProxyPlannerCachedParallel(b *testing.B) {
	ctx := context.Background()
	planner := proxyPlanner{cache: newProxyPlanCache()}
	in := benchPlanInput()
	if _, err := planner.Plan(ctx, in); err != nil {
		b.Skipf("live vault/route unavailable: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := planner.Plan(ctx, in); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func BenchmarkProxyPlannerAIGatewayUncached(b *testing.B) {
	ctx := context.Background()
	planner := proxyPlanner{}
	in := benchAIGatewayPlanInput()
	if _, err := planner.Plan(ctx, in); err != nil {
		b.Skipf("live ai-gateway route unavailable: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := planner.Plan(ctx, in); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkProxyPlannerAIGatewayCached(b *testing.B) {
	ctx := context.Background()
	planner := proxyPlanner{cache: newProxyPlanCache()}
	in := benchAIGatewayPlanInput()
	if _, err := planner.Plan(ctx, in); err != nil {
		b.Skipf("live ai-gateway route unavailable: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := planner.Plan(ctx, in); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBuildGatewayInventoryAIGateway(b *testing.B) {
	ctx := context.Background()
	reg, cat, _, err := loadPickOverlays(ctx, "")
	if err != nil {
		b.Skipf("overlays unavailable: %v", err)
	}
	provDir := filepath.Join(paths.StateDir(), "providers")
	now := time.Now().UTC()
	filter := inventoryFilter{agent: route.AgentClaude, provider: route.ProviderAIGateway}
	inv, err := buildGatewayInventory(ctx, "", reg, cat, provDir, now, filter)
	if err != nil || len(inv.Entries) == 0 {
		b.Skipf("ai-gateway inventory empty: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := buildGatewayInventory(ctx, "", reg, cat, provDir, now, filter); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkServedRowsAIGateway(b *testing.B) {
	ctx := context.Background()
	reg, cat, _, err := loadPickOverlays(ctx, "")
	if err != nil {
		b.Skipf("overlays unavailable: %v", err)
	}
	if len(servedRows(reg, cat, route.ProviderAIGateway, "")) == 0 {
		b.Skip("no ai-gateway served rows")
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if len(servedRows(reg, cat, route.ProviderAIGateway, "")) == 0 {
			b.Fatal("expected non-empty ai-gateway served rows")
		}
	}
}

func BenchmarkBuildPiPoolSpecs(b *testing.B) {
	ctx := context.Background()
	store, err := OpenVaultReadOnly(ctx, "")
	if err != nil {
		b.Skipf("vault unavailable: %v", err)
	}
	defer func() { _ = store.Close() }()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		specs := buildPiPoolSpecs(DefaultProxyAddr, store)
		if len(specs) == 0 {
			b.Fatal("expected non-empty pi pool specs")
		}
	}
}
