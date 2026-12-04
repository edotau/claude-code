package pick

import (
	"errors"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/provider/routing/quota"
	"github.com/edotau/claude-code/internal/provider/routing/table"
)

func fixtureInventory() reach.Inventory {
	return reach.Inventory{
		Schema: 1,
		Entries: []reach.ReachEntry{
			{
				Agent: route.AgentClaude, Provider: route.ProviderDatabricks, Profile: "p1",
				Model: "claude-sonnet-4", Wire: route.WireAnthropic, Runner: route.RunnerCLI,
				Exposure: reach.ExposureProxy, Verified: true,
			},
			{
				Agent: route.AgentClaude, Provider: route.ProviderDatabricks, Profile: "p2",
				Model: "claude-sonnet-4", Wire: route.WireAnthropic, Runner: route.RunnerCLI,
				Exposure: reach.ExposureProxy, Verified: true,
			},
			{
				Agent: route.AgentCodex, Provider: route.ProviderOpenAI, Profile: "main",
				Model: "gpt-5", Wire: route.WireResponses, Runner: route.RunnerCLI,
				Exposure: reach.ExposureRealCredential, Verified: true,
			},
		},
	}
}

func TestPlanTierAndDirectSelection(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tbl, err := table.LoadJSON([]byte(`{
		"schema": 1,
		"pool": "auto",
		"tiers": {"standard": {"auto": [
			{"agent":"claude","provider":"databricks","model":"claude-sonnet-4"},
			{"agent":"codex","provider":"openai","model":"gpt-5"}
		]}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	plan, err := Plan(Input{Overlay: route.Overlay{Tier: route.TierStandard}, Inventory: fixtureInventory(), Table: tbl, Now: now})
	if err != nil || len(plan.Hops) != 1 || plan.Hops[0].Role != route.HopLead || plan.Hops[0].Route.Profile != "p1" {
		t.Fatalf("Plan(standard) = %+v, %v; want lead hop on p1", plan.Hops, err)
	}
	direct, err := Plan(Input{
		Overlay: route.Overlay{Tier: route.TierStandard, Direct: true}, Inventory: fixtureInventory(), Table: tbl, Now: now,
	})
	if err != nil || len(direct.Hops) != 1 || direct.Hops[0].Route.Agent != route.AgentCodex || !direct.Hops[0].Route.Direct {
		t.Fatalf("Plan(direct) = %+v, %v; want direct codex hop", direct.Hops, err)
	}
}

func TestPlanQuotaHoldAndUnserved(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tbl, err := table.LoadJSON([]byte(`{
		"schema": 1,
		"pool": "auto",
		"pins": {"claude":{"provider":"databricks","model":"claude-sonnet-4"}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	tr, err := quota.NewTracker("")
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.RecordQuotaExhausted(route.ProviderDatabricks.Login("p1"), "claude-sonnet-4", now.Add(time.Hour), now); err != nil {
		t.Fatal(err)
	}
	plan, err := Plan(Input{Overlay: route.Overlay{Agent: route.AgentClaude}, Inventory: fixtureInventory(), Table: tbl, Quota: tr, Now: now})
	if err != nil || len(plan.Hops) != 1 || plan.Hops[0].Route.Profile != "p2" {
		t.Fatalf("Plan(p1 held) = %+v, %v; want lead hop on p2", plan.Hops, err)
	}
	unserved, err := Plan(Input{
		Overlay: route.Overlay{Agent: route.AgentClaude, Model: "claude-sonet-4"}, Inventory: fixtureInventory(), Table: tbl, Now: now,
	})
	if !errors.Is(err, models.ErrUnserved) || len(unserved.Hops) != 0 {
		t.Fatalf("Plan(unserved) = %d hops, %v; want 0 hops and ErrUnserved", len(unserved.Hops), err)
	}
}

func TestPlanRejectsInvalidInput(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	cases := []Input{
		{Overlay: route.Overlay{Agent: route.AgentClaude}, Inventory: fixtureInventory()},
		{Overlay: route.Overlay{Agent: "pi"}, Inventory: fixtureInventory(), Now: now},
		{Overlay: route.Overlay{Model: "openai/gpt-5"}, Inventory: fixtureInventory(), Now: now},
	}
	for i, in := range cases {
		plan, err := Plan(in)
		if err == nil || len(plan.Hops) != 0 || plan.Reason == "" {
			t.Errorf("case %d: Plan() = %d hops, reason %q, err %v; want error and no hops", i, len(plan.Hops), plan.Reason, err)
		}
	}
}
