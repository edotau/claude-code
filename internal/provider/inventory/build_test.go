package inventory

import (
	"slices"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
)

func TestBuildAndNearestModels(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	okLogin := route.ProviderDatabricks.Login("acct")
	badLogin := route.ProviderAnthropic.Login("old")
	logins := map[route.LoginID]reach.LoginState{
		okLogin:  {Login: okLogin, Provider: route.ProviderDatabricks, Profile: "acct", Health: reach.HealthOK},
		badLogin: {Login: badLogin, Provider: route.ProviderAnthropic, Profile: "old", Health: reach.HealthExpired, UpdatedAt: now},
	}
	served := map[route.LoginID][]reach.ServedModel{
		okLogin: {
			{ID: "claude-sonnet-4", Wire: route.WireAnthropic, Ready: true},
			{ID: "claude-haiku-4", Wire: route.WireAnthropic, State: "PENDING"},
		},
	}
	cells := []CellSpec{
		{
			Agent: route.AgentClaude, Provider: route.ProviderDatabricks, Profile: "acct",
			Wire: route.WireAnthropic, Runner: route.RunnerCLI, Direct: true, RequireServed: true,
			Models: []route.ModelID{"claude-sonnet-4", "claude-haiku-4", "missing-model"},
		},
		{
			Agent: route.AgentClaude, Provider: route.ProviderAnthropic, Profile: "old",
			Wire: route.WireAnthropic, Runner: route.RunnerCLI, Models: []route.ModelID{"claude-opus-4"},
		},
		{Agent: "", Provider: route.ProviderOpenAI, Profile: "acct", Wire: route.WireOpenAI, Runner: route.RunnerCLI},
	}
	inv := Build(now, logins, served, cells)
	if inv.Schema != 1 || len(inv.Entries) != 1 || len(inv.Unavailable) != 4 {
		t.Fatalf("Build() = schema %d, %d entries, %d unavailable; want 1, 1, 4", inv.Schema, len(inv.Entries), len(inv.Unavailable))
	}
	entry := inv.Entries[0]
	if entry.Model != "claude-sonnet-4" || !entry.Verified || entry.Exposure != reach.ExposureRealCredential {
		t.Fatalf("entry = %+v; want verified direct claude-sonnet-4", entry)
	}
	if got := NearestModels(inv, "sonnet", 2); !slices.Equal(got, []route.ModelID{"claude-sonnet-4"}) {
		t.Fatalf("NearestModels(sonnet) = %v; want [claude-sonnet-4]", got)
	}
	if got := NearestModels(inv, "", 2); len(got) != 0 {
		t.Fatalf("NearestModels(empty) = %v; want empty", got)
	}
}
