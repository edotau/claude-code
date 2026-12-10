package gateway

import (
	"context"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/proxy/daemon"
)

func benchPlanInput() daemon.PlanInput {
	return daemon.PlanInput{
		Wire:    route.WireOpenAI,
		Model:   route.ModelID("claude-sonnet-5-5"),
		Profile: route.ProfileID("digitalbtd-digitalbtd-user-prod"),
		Claims: auth.SessionClaims{
			Agent: route.AgentClaude,
			Nonce: "bench-nonce",
		},
	}
}

func BenchmarkProxyPlannerUncached(b *testing.B) {
	ctx := context.Background()
	planner := proxyPlanner{vault: &lazyVault{}}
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
	planner := proxyPlanner{vault: &lazyVault{}, cache: newProxyPlanCache()}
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
	planner := proxyPlanner{vault: &lazyVault{}, cache: newProxyPlanCache()}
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
