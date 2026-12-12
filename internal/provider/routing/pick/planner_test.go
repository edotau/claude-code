package pick

import (
	"errors"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/provider/routing/quota"
	"github.com/edotau/claude-code/internal/provider/routing/slots"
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

func dbxCatalog(t *testing.T) *models.Catalog {
	t.Helper()
	cat, err := models.NewCatalog([]models.ModelMeta{
		{ID: "claude-fable-5-2", Family: "claude", Tier: route.TierFrontier, Wire: route.WireAnthropic},
		{ID: "claude-opus-5-5", Family: "claude", Tier: route.TierDeep, Wire: route.WireAnthropic},
		{ID: "claude-sonnet-5-5", Family: "claude", Tier: route.TierStandard, Wire: route.WireAnthropic},
		{ID: "claude-haiku-5-5", Family: "claude", Tier: route.TierFast, Wire: route.WireAnthropic},
		{ID: "gpt-6-1-sol", Family: "gpt", Tier: route.TierStandard, Wire: route.WireResponses},
		{ID: "gemini-4-argon", Family: "gemini", Tier: route.TierStandard, Wire: route.WireGemini},
	})
	if err != nil {
		t.Fatal(err)
	}
	return cat
}

func dbxTable(t *testing.T, defaultPool string) *table.Table {
	t.Helper()
	raw := []byte(`{
		"schema": 1,
		"pool": "` + defaultPool + `",
		"pins": {
			"claude":   {"provider": "anthropic",  "model": "claude-sonnet-5-5", "runner": "cli"},
			"codex":    {"provider": "databricks", "model": "gpt-6-1-sol",       "runner": "cli"},
			"gemini":   {"provider": "google",     "model": "gemini-4-argon",    "runner": "cli"},
			"opencode": {"provider": "databricks", "model": "claude-sonnet-5-5", "runner": "serve"}
		},
		"tiers": {
			"standard": {
				"databricks": [
					{"agent": "claude",   "provider": "databricks", "model": "claude-sonnet-5-5", "runner": "pi"},
					{"agent": "codex",    "provider": "databricks", "model": "gpt-6-1-sol",       "runner": "cli"},
					{"agent": "gemini",   "provider": "databricks", "model": "gemini-4-argon",    "runner": "cli"},
					{"agent": "opencode", "provider": "databricks", "model": "claude-sonnet-5-5", "runner": "serve"}
				],
				"native": [
					{"agent": "claude", "provider": "anthropic", "model": "claude-sonnet-5-5", "runner": "cli"},
					{"agent": "codex",  "provider": "openai",    "model": "gpt-6-1-sol",       "runner": "cli"}
				],
				"auto": [
					{"agent": "claude", "provider": "anthropic",  "model": "claude-sonnet-5-5", "runner": "cli"},
					{"agent": "claude", "provider": "databricks", "model": "claude-sonnet-5-5", "runner": "pi"}
				]
			}
		}
	}`)
	tbl, err := table.LoadJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	return tbl
}

func dbxServedModels() []reach.ServedModel {
	return []reach.ServedModel{
		{ID: "databricks-claude-sonnet-5-5", Family: "claude", Wire: route.WireAnthropic, Ready: true, State: "READY"},
		{ID: "databricks-gpt-6-1-sol", Family: "gpt", Wire: route.WireResponses, Ready: true, State: "READY"},
		{ID: "databricks-gemini-4-argon", Family: "gemini", Wire: route.WireGemini, Ready: true, State: "READY"},
	}
}

func appendDbxProfile(inv *reach.Inventory, prof route.ProfileID, verified bool) {
	cells := []struct {
		agent  route.AgentID
		model  route.ModelID
		wire   route.Wire
		runner route.Runner
	}{
		{route.AgentClaude, "claude-sonnet-5-5", route.WireAnthropic, route.RunnerPi},
		{route.AgentClaude, "claude-sonnet-5-5", route.WireAnthropic, route.RunnerCLI},
		{route.AgentCodex, "gpt-6-1-sol", route.WireResponses, route.RunnerCLI},
		{route.AgentGemini, "gemini-4-argon", route.WireGemini, route.RunnerCLI},
		{route.AgentOpencode, "claude-sonnet-5-5", route.WireAnthropic, route.RunnerServe},
	}
	for _, c := range cells {
		inv.Entries = append(inv.Entries, reach.ReachEntry{
			Agent: c.agent, Provider: route.ProviderDatabricks, Profile: prof,
			Model: c.model, Wire: c.wire, Runner: c.runner, Exposure: reach.ExposureProxy, Verified: verified,
		})
	}
}

func multiProfileInventory() reach.Inventory {
	dev := route.ProviderDatabricks.Login("dev")
	prod := route.ProviderDatabricks.Login("prod")
	m2mDev := route.ProviderDatabricks.Login("digitalbtd-digitalbtd-user-dev")
	m2mProd := route.ProviderDatabricks.Login("digitalbtd-digitalbtd-user-prod")
	qa := route.ProviderDatabricks.Login("qa")
	empty := route.ProviderDatabricks.Login("empty")
	unprobed := route.ProviderDatabricks.Login("cold")
	anth := route.ProviderAnthropic.Login("main")
	oai := route.ProviderOpenAI.Login("main")
	goog := route.ProviderGoogle.Login("main")

	inv := reach.Inventory{
		Schema: 1,
		Logins: map[route.LoginID]reach.LoginState{
			dev:      {Login: dev, Health: reach.HealthOK, HostURL: "https://dev.cloud.databricks.com"},
			prod:     {Login: prod, Health: reach.HealthOK, HostURL: "https://prod.cloud.databricks.com"},
			m2mDev:   {Login: m2mDev, Health: reach.HealthUnknown, HostURL: "https://dev.cloud.databricks.com"},
			m2mProd:  {Login: m2mProd, Health: reach.HealthUnknown, HostURL: "https://prod.cloud.databricks.com"},
			qa:       {Login: qa, Health: reach.HealthNeedsLogin, HostURL: "https://qa.cloud.databricks.com"},
			empty:    {Login: empty, Health: reach.HealthOK, HostURL: "https://empty.cloud.databricks.com"},
			unprobed: {Login: unprobed, Health: reach.HealthUnknown, HostURL: "https://cold.cloud.databricks.com"},
			anth:     {Login: anth, Health: reach.HealthNeedsLogin},
			oai:      {Login: oai, Health: reach.HealthOK},
			goog:     {Login: goog, Health: reach.HealthOK},
		},
		Served: map[route.LoginID][]reach.ServedModel{
			dev:     dbxServedModels(),
			prod:    dbxServedModels(),
			m2mDev:  dbxServedModels(),
			m2mProd: dbxServedModels(),
			qa:      dbxServedModels(),
			empty:   {},
		},
		Entries: []reach.ReachEntry{
			{Agent: route.AgentClaude, Provider: route.ProviderAnthropic, Profile: "main", Model: "claude-sonnet-5-5", Wire: route.WireAnthropic, Runner: route.RunnerCLI, Exposure: reach.ExposureRealCredential},
			{Agent: route.AgentClaude, Provider: route.ProviderAnthropic, Profile: "main", Model: "claude-fable-5-2", Wire: route.WireAnthropic, Runner: route.RunnerCLI, Exposure: reach.ExposureRealCredential},
			{Agent: route.AgentCodex, Provider: route.ProviderOpenAI, Profile: "main", Model: "gpt-6-1-sol", Wire: route.WireResponses, Runner: route.RunnerCLI, Exposure: reach.ExposureRealCredential, Verified: true},
			{Agent: route.AgentGemini, Provider: route.ProviderGoogle, Profile: "main", Model: "gemini-4-argon", Wire: route.WireGemini, Runner: route.RunnerCLI, Exposure: reach.ExposureRealCredential, Verified: true},
		},
	}
	appendDbxProfile(&inv, "qa", false)
	appendDbxProfile(&inv, "empty", false)
	appendDbxProfile(&inv, "cold", false)
	appendDbxProfile(&inv, "dev", true)
	appendDbxProfile(&inv, "prod", true)
	appendDbxProfile(&inv, "digitalbtd-digitalbtd-user-dev", false)
	appendDbxProfile(&inv, "digitalbtd-digitalbtd-user-prod", false)
	return inv
}

func TestDatabricksPoolOverridesAgentPinAndExcludesNonDatabricks(t *testing.T) {
	now := time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)
	cat := dbxCatalog(t)
	tbl := dbxTable(t, "auto")
	inv := multiProfileInventory()
	// Even if anthropic is healthy, --pool databricks must strictly exclude it across all fallback modes.
	inv.Logins[route.ProviderAnthropic.Login("main")] = reach.LoginState{
		Login: route.ProviderAnthropic.Login("main"), Health: reach.HealthOK,
	}

	modes := []route.FallbackMode{route.FallbackNone, route.FallbackPin, route.FallbackAgents, route.FallbackAll}
	for _, mode := range modes {
		plan, err := Plan(Input{
			Overlay:   route.Overlay{Agent: route.AgentClaude, Pool: route.PoolDatabricks, Fallback: mode},
			Task:      "implement parser",
			Inventory: inv, Catalog: cat, Table: tbl, Now: now,
		})
		if err != nil || len(plan.Hops) == 0 {
			t.Fatalf("fallback=%s: Plan() = %d hops, %v (reason: %s)", mode, len(plan.Hops), err, plan.Reason)
		}
		for _, hop := range plan.Hops {
			if hop.Route.Provider != route.ProviderDatabricks {
				t.Fatalf("fallback=%s: admitted non-databricks hop %s", mode, hop.Route.ID())
			}
			if hop.Route.Profile == "qa" || hop.Route.Profile == "empty" {
				t.Fatalf("fallback=%s: admitted unhealthy profile %q", mode, hop.Route.Profile)
			}
		}
		if mode == route.FallbackAll && len(plan.Hops) > 1 && plan.Hops[1].Role != route.HopSibling {
			t.Fatalf("fallback=all: hop[1] = %s (%s); want same-model Databricks sibling before cross-agent",
				plan.Hops[1].Route.ID(), plan.Hops[1].Role)
		}
	}
}

func TestDatabricksProviderAndDefaultPoolStrictness(t *testing.T) {
	now := time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)
	cat := dbxCatalog(t)
	inv := multiProfileInventory()
	inv.Logins[route.ProviderAnthropic.Login("main")] = reach.LoginState{
		Login: route.ProviderAnthropic.Login("main"), Health: reach.HealthOK,
	}

	// --provider databricks without --pool drops anthropic pin and stays strictly on Databricks under FallbackAll.
	provPlan, err := Plan(Input{
		Overlay:   route.Overlay{Agent: route.AgentClaude, Provider: route.ProviderDatabricks, Fallback: route.FallbackAll},
		Task:      "implement parser",
		Inventory: inv, Catalog: cat, Table: dbxTable(t, "auto"), Now: now,
	})
	if err != nil || len(provPlan.Hops) == 0 {
		t.Fatalf("provider=databricks: Plan() = %d hops, %v", len(provPlan.Hops), err)
	}
	for _, hop := range provPlan.Hops {
		if hop.Route.Provider != route.ProviderDatabricks {
			t.Fatalf("provider=databricks: leaked non-databricks hop %s", hop.Route.ID())
		}
	}

	// Table default pool=databricks overrides non-Databricks claude pin unless --provider anthropic is explicit.
	tblPlan, err := Plan(Input{
		Overlay:   route.Overlay{Agent: route.AgentClaude},
		Task:      "implement parser",
		Inventory: inv, Catalog: cat, Table: dbxTable(t, "databricks"), Now: now,
	})
	if err != nil || len(tblPlan.Hops) != 1 || tblPlan.Hops[0].Route.Provider != route.ProviderDatabricks {
		t.Fatalf("table default pool=databricks: got %+v, %v; want databricks", tblPlan.Hops, err)
	}
	explicitAnth, err := Plan(Input{
		Overlay:   route.Overlay{Agent: route.AgentClaude, Provider: route.ProviderAnthropic},
		Task:      "implement parser",
		Inventory: inv, Catalog: cat, Table: dbxTable(t, "databricks"), Now: now,
	})
	if err != nil || len(explicitAnth.Hops) != 1 || explicitAnth.Hops[0].Route.Provider != route.ProviderAnthropic {
		t.Fatalf("explicit provider=anthropic: got %+v, %v; want anthropic", explicitAnth.Hops, err)
	}
}

func TestDatabricksPoolRejectsAnthropicOnlyModelAndHonorsRunner(t *testing.T) {
	now := time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)
	cat := dbxCatalog(t)
	inv := multiProfileInventory()

	// claude-fable-5-2 is only on anthropic; --pool databricks must fail with ErrUnserved.
	_, err := Plan(Input{
		Overlay:   route.Overlay{Agent: route.AgentClaude, Pool: route.PoolDatabricks, Model: "claude-fable-5-2"},
		Inventory: inv, Catalog: cat, Table: dbxTable(t, "auto"), Now: now,
	})
	if !errors.Is(err, models.ErrUnserved) {
		t.Fatalf("unserved on databricks: err = %v; want ErrUnserved", err)
	}

	// Explicit --runner cli with --pool databricks must not fail against table's default runner=pi.
	cliPlan, err := Plan(Input{
		Overlay:   route.Overlay{Agent: route.AgentClaude, Pool: route.PoolDatabricks, Runner: route.RunnerCLI},
		Task:      "implement parser",
		Inventory: inv, Catalog: cat, Table: dbxTable(t, "auto"), Now: now,
	})
	if err != nil || len(cliPlan.Hops) != 1 || cliPlan.Hops[0].Route.Runner != route.RunnerCLI ||
		cliPlan.Hops[0].Route.Provider != route.ProviderDatabricks {
		t.Fatalf("pool=databricks runner=cli: got %+v, %v; want databricks cli", cliPlan.Hops, err)
	}
}

func dispatchAndAcquire(
	t *testing.T, inv reach.Inventory, cat *models.Catalog, tbl *table.Table, sm *slots.Manager, now time.Time,
) (route.Resolved, slots.Slot) {
	t.Helper()
	plan, err := Plan(Input{
		Overlay:   route.Overlay{Agent: route.AgentClaude, Pool: route.PoolDatabricks},
		Task:      "implement parser",
		Inventory: inv, Catalog: cat, Table: tbl, Slots: sm, Now: now,
	})
	if err != nil || len(plan.Hops) != 1 {
		t.Fatalf("Plan() = %+v, %v (reason: %s)", plan.Hops, err, plan.Reason)
	}
	r := plan.Hops[0].Route
	if r.Provider != route.ProviderDatabricks {
		t.Fatalf("provider = %s; want databricks", r.Provider)
	}
	sl, err := sm.Acquire(slots.Slot{Login: r.Login})
	if err != nil {
		t.Fatalf("Acquire(%s): %v", r.Login, err)
	}
	return r, sl
}

func TestDatabricksRotationSkipsNeedsLoginAndSpreadsAcrossHealthyProfiles(t *testing.T) {
	now := time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)
	cat, tbl, inv := dbxCatalog(t), dbxTable(t, "auto"), multiProfileInventory()
	sm, err := slots.NewManager("", 4)
	if err != nil {
		t.Fatal(err)
	}
	want := []route.ProfileID{"dev", "prod", "digitalbtd-digitalbtd-user-dev", "digitalbtd-digitalbtd-user-prod"}

	// Concurrent dispatches hit all 4 ready profiles, skipping qa/empty/cold/anthropic.
	seen := map[route.ProfileID]int{}
	var acquired []slots.Slot
	for range 4 {
		r, sl := dispatchAndAcquire(t, inv, cat, tbl, sm, now)
		seen[r.Profile]++
		acquired = append(acquired, sl)
	}
	for _, p := range want {
		if seen[p] != 1 {
			t.Fatalf("concurrent spread = %v; want 1 on each of %v", seen, want)
		}
	}
	for _, sl := range acquired {
		if err := sm.Release(sl.ID); err != nil {
			t.Fatal(err)
		}
	}

	// Sequential dispatches after release still round-robin via least-recently-picked Last sequence.
	seq := map[route.ProfileID]int{}
	for range 4 {
		r, sl := dispatchAndAcquire(t, inv, cat, tbl, sm, now)
		seq[r.Profile]++
		if err := sm.Release(sl.ID); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range want {
		if seq[p] != 1 {
			t.Fatalf("post-release spread = %v; want 1 on each of %v", seq, want)
		}
	}
}

func TestDatabricksMultiDispatchSpreadAcrossModelsAndProfiles(t *testing.T) {
	now := time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)
	cat := dbxCatalog(t)
	tbl := dbxTable(t, "auto")
	inv := multiProfileInventory()
	sm, err := slots.NewManager("", 4)
	if err != nil {
		t.Fatal(err)
	}

	seenProfiles := map[route.ProfileID]int{}
	seenModels := map[route.ModelID]int{}
	seenAgents := map[route.AgentID]int{}
	for i := range uint64(4) {
		plan, err := Plan(Input{
			Overlay:   route.Overlay{Pool: route.PoolDatabricks, Tier: route.TierStandard},
			Inventory: inv, Catalog: cat, Table: tbl.WithCursor(i), Slots: sm, Now: now,
		})
		if err != nil || len(plan.Hops) != 1 {
			t.Fatalf("cursor %d: Plan() = %+v, %v", i, plan.Hops, err)
		}
		r := plan.Hops[0].Route
		if r.Provider != route.ProviderDatabricks {
			t.Fatalf("cursor %d: provider = %s; want databricks", i, r.Provider)
		}
		seenProfiles[r.Profile]++
		seenModels[r.Model]++
		seenAgents[r.Agent]++
		if _, err := sm.Acquire(slots.Slot{Login: r.Login}); err != nil {
			t.Fatal(err)
		}
	}
	if len(seenProfiles) != 4 || len(seenModels) < 3 || len(seenAgents) != 4 {
		t.Fatalf("spread profiles=%v models=%v agents=%v; want 4 profiles, >=3 models, 4 agents",
			seenProfiles, seenModels, seenAgents)
	}
}

func TestDatabricksServedNotReadyAndAutoFallbackCatalog(t *testing.T) {
	now := time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)
	cat := dbxCatalog(t)
	inv := multiProfileInventory()
	dev := route.ProviderDatabricks.Login("dev")
	// Mark dev's prefixed Databricks model not ready; must skip dev and pick another healthy profile.
	inv.Served[dev] = []reach.ServedModel{
		{ID: "databricks-claude-sonnet-5-5", Family: "claude", Wire: route.WireAnthropic, Ready: false, State: "NOT_READY"},
	}

	// Table with only non-Databricks auto entries still resolves Databricks catalog models under --pool databricks.
	autoOnlyTbl, err := table.LoadJSON([]byte(`{
		"schema": 1,
		"pool": "auto",
		"tiers": {"standard": {"auto": [
			{"agent": "claude", "provider": "anthropic", "model": "claude-sonnet-5-5", "runner": "cli"}
		]}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	plan, err := Plan(Input{
		Overlay:   route.Overlay{Agent: route.AgentClaude, Pool: route.PoolDatabricks, Tier: route.TierStandard},
		Inventory: inv, Catalog: cat, Table: autoOnlyTbl, Now: now,
	})
	if err != nil || len(plan.Hops) != 1 {
		t.Fatalf("auto-only table with pool=databricks: Plan() = %+v, %v (reason: %s)", plan.Hops, err, plan.Reason)
	}
	r := plan.Hops[0].Route
	if r.Provider != route.ProviderDatabricks || r.Profile == "dev" || r.Profile == "qa" || r.Profile == "empty" || r.Profile == "cold" {
		t.Fatalf("picked %s; want healthy ready databricks profile other than dev/qa/empty/cold", r.ID())
	}
}

// A session's login does not depend on the order candidates arrive in, and sessions spread over the logins.
func TestStickyLoginIsStableAndSpreads(t *testing.T) {
	logins := []route.LoginID{"databricks·dev", "databricks·prod", "databricks·lab"}
	seen := map[route.LoginID]bool{}
	for _, session := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l"} {
		first := stickyLogin(session, logins)
		if again := stickyLogin(session, []route.LoginID{logins[2], logins[0], logins[1]}); again != first {
			t.Fatalf("session %s moved from %s to %s when the order changed", session, first, again)
		}
		seen[first] = true
	}
	if len(seen) != len(logins) {
		t.Fatalf("12 sessions reached %d of %d logins", len(seen), len(logins))
	}
}

func TestPlanSkipsMagnitudeDuringActiveTraining(t *testing.T) {
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	inv := reach.Inventory{
		Schema: 1,
		Entries: []reach.ReachEntry{
			{
				Agent: route.AgentClaude, Provider: route.ProviderMagnitude, Profile: "magnitude",
				Model: "qwen3-8-27b", Wire: route.WireOpenAI, Runner: route.RunnerPi,
				Exposure: reach.ExposureProxy, Verified: true,
			},
			{
				Agent: route.AgentClaude, Provider: route.ProviderDatabricks, Profile: "dev",
				Model: "claude-sonnet-5-5", Wire: route.WireAnthropic, Runner: route.RunnerPi,
				Exposure: reach.ExposureProxy, Verified: true,
			},
		},
	}
	tbl, err := table.LoadJSON([]byte(`{
		"schema": 1,
		"pool": "auto",
		"tiers": {"standard": {"auto": [
			{"agent": "claude", "provider": "magnitude", "model": "qwen3-8-27b", "runner": "pi"},
			{"agent": "claude", "provider": "databricks", "model": "claude-sonnet-5-5", "runner": "pi"}
		]}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	plan, err := Plan(Input{
		Overlay:   route.Overlay{Agent: route.AgentClaude, Pool: route.PoolAuto, Tier: route.TierStandard},
		Inventory: inv, Table: tbl, Training: "pid 43073: open-jev-v11", Now: now,
	})
	if err != nil || len(plan.Hops) != 1 {
		t.Fatalf("Plan(training) = (%+v, %v), want 1 cloud hop", plan.Hops, err)
	}
	if plan.Hops[0].Route.Provider != route.ProviderDatabricks {
		t.Fatalf("lead provider = %s, want databricks", plan.Hops[0].Route.Provider)
	}
	foundSkip := false
	for _, s := range plan.Skipped {
		if s.Gate == "training" {
			foundSkip = true
			break
		}
	}
	if !foundSkip {
		t.Fatalf("skipped = %+v, want gate=training skip for magnitude", plan.Skipped)
	}
}

func TestPlanAuthFilterUnlocksSiblingProfile(t *testing.T) {
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	tbl, err := table.LoadJSON([]byte(`{
		"schema": 1,
		"pool": "auto",
		"pins": {"claude": {"agent":"claude","provider":"anthropic","profile":"ultra","model":"claude-sonnet-5-5","runner":"cli"}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	invAPIOnly := reach.Inventory{
		Schema: 1,
		Entries: []reach.ReachEntry{{
			Agent: route.AgentClaude, Provider: route.ProviderAnthropic, Profile: "api",
			Model: "claude-sonnet-5-5", Wire: route.WireAnthropic, Runner: route.RunnerCLI,
			Exposure: reach.ExposureProxy, Verified: true,
		}},
	}
	plan, err := Plan(Input{
		Overlay:   route.Overlay{Agent: route.AgentClaude, Provider: route.ProviderAnthropic, Auth: "key"},
		Inventory: invAPIOnly, Table: tbl, Now: now,
	})
	if err != nil || len(plan.Hops) != 1 || plan.Hops[0].Route.Profile != "api" {
		t.Fatalf("Plan(--apikey) = %+v, %v; want sibling profile api", plan.Hops, err)
	}
}

func TestPlanTierEntryProfilePreference(t *testing.T) {
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	tbl, err := table.LoadJSON([]byte(`{
		"schema": 1,
		"pool": "auto",
		"tiers": {"standard": {"native": [
			{"agent":"gemini","provider":"google","profile":"agy","model":"gemini-4-argon","runner":"cli","effort":"medium"}
		]}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	invGoogle := reach.Inventory{
		Schema: 1,
		Entries: []reach.ReachEntry{
			{
				Agent: route.AgentGemini, Provider: route.ProviderGoogle, Profile: "gemini-api",
				Model: "gemini-4-argon", Wire: route.WireGemini, Runner: route.RunnerCLI,
				Exposure: reach.ExposureProxy, Verified: true,
			},
			{
				Agent: route.AgentGemini, Provider: route.ProviderGoogle, Profile: "agy",
				Model: "gemini-4-argon", Wire: route.WireGemini, Runner: route.RunnerCLI,
				Exposure: reach.ExposureNone, Verified: true,
			},
		},
	}
	tierPlan, err := Plan(Input{
		Overlay:   route.Overlay{Agent: route.AgentGemini, Pool: route.PoolNative, Tier: route.TierStandard},
		Inventory: invGoogle, Table: tbl, Now: now,
	})
	if err != nil || len(tierPlan.Hops) != 1 || tierPlan.Hops[0].Route.Profile != "agy" || tierPlan.Hops[0].Route.Effort != route.EffortMedium {
		t.Fatalf("Plan(tier profile) = %+v, %v; want google·agy medium", tierPlan.Hops, err)
	}
}

func spWorkspaceInventory() reach.Inventory {
	profiles := []struct {
		id   route.ProfileID
		host string
		auth reach.AuthKind
	}{
		{"dev", "https://dev.example", reach.AuthOAuth},
		{"user-dev", "https://dev.example", reach.AuthM2M},
		{"qa", "https://qa.example", reach.AuthOAuth},
		{"user-qa", "https://qa.example", reach.AuthM2M},
		{"prod", "https://prod.example", reach.AuthOAuth},
		{"user-prod", "https://prod.example", reach.AuthM2M},
	}
	inv := reach.Inventory{Schema: 1, Logins: map[route.LoginID]reach.LoginState{}}
	for _, p := range profiles {
		login := route.ProviderDatabricks.Login(p.id)
		inv.Logins[login] = reach.LoginState{Login: login, HostURL: p.host, Auth: p.auth, Health: reach.HealthOK}
		inv.Entries = append(inv.Entries, reach.ReachEntry{
			Agent: route.AgentClaude, Provider: route.ProviderDatabricks, Profile: p.id,
			Model: "claude-haiku-5-5", Wire: route.WireAnthropic, Runner: route.RunnerCLI,
			Exposure: reach.ExposureProxy, Verified: true,
		})
	}
	return inv
}

func TestDatabricksServicePrincipalLeadsPerWorkspace(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	tbl, err := table.LoadJSON([]byte(`{"schema":1,"pool":"auto"}`))
	if err != nil {
		t.Fatal(err)
	}
	inv := spWorkspaceInventory()
	sm, err := slots.NewManager(t.TempDir(), 4)
	if err != nil {
		t.Fatal(err)
	}
	ov := route.Overlay{Agent: route.AgentClaude, Provider: route.ProviderDatabricks, Model: "claude-haiku-5-5", Fallback: route.FallbackAgents}
	plan, err := Plan(Input{Overlay: ov, Inventory: inv, Table: tbl, Slots: sm, Now: now})
	if err != nil || len(plan.Hops) != 6 {
		t.Fatalf("Plan() = (%d hops, %v), want 6 hops", len(plan.Hops), err)
	}
	for i := 0; i < 6; i += 2 {
		lead, partner := plan.Hops[i].Route.Login, plan.Hops[i+1].Route.Login
		if inv.Logins[lead].Auth != reach.AuthM2M || inv.Logins[partner].Auth != reach.AuthOAuth || inv.Logins[lead].HostURL != inv.Logins[partner].HostURL {
			t.Fatalf("pair %d = (%s, %s), want m2m then same-host oauth", i/2, lead, partner)
		}
	}
	firstLead := plan.Hops[0].Route.Login
	slot, err := sm.Acquire(slots.Slot{Login: firstLead})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sm.Release(slot.ID) }()
	next, err := Plan(Input{Overlay: ov, Inventory: inv, Table: tbl, Slots: sm, Now: now})
	if err != nil || len(next.Hops) == 0 {
		t.Fatalf("Plan(after slot) = (%+v, %v)", next.Hops, err)
	}
	nextLead := next.Hops[0].Route.Login
	if nextLead == firstLead || inv.Logins[nextLead].Auth != reach.AuthM2M || inv.Logins[nextLead].HostURL == inv.Logins[firstLead].HostURL {
		t.Fatalf("rotated lead = %s, want a different workspace's m2m profile (not %s)", nextLead, firstLead)
	}
}

func TestCanonicalGeminiDottedAndPreview(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	tbl, err := table.LoadJSON([]byte(`{"schema":1,"pool":"auto"}`))
	if err != nil {
		t.Fatal(err)
	}
	inv := reach.Inventory{
		Schema: 1,
		Logins: map[route.LoginID]reach.LoginState{
			"ai-gateway·gw-dev": {Login: "ai-gateway·gw-dev", Health: reach.HealthOK},
		},
		Entries: []reach.ReachEntry{
			{Agent: route.AgentGemini, Provider: route.ProviderAIGateway, Profile: "gw-dev",
				Model: "gemini-4-carbon", Wire: route.WireGemini, Runner: route.RunnerCLI,
				Exposure: reach.ExposureProxy, Verified: true},
			{Agent: route.AgentGemini, Provider: route.ProviderAIGateway, Profile: "gw-dev",
				Model: "gemini-3-8-flash", Wire: route.WireGemini, Runner: route.RunnerCLI,
				Exposure: reach.ExposureProxy, Verified: true},
			{Agent: route.AgentGemini, Provider: route.ProviderAIGateway, Profile: "gw-dev",
				Model: "gemini-3-1-flash-lite", Wire: route.WireGemini, Runner: route.RunnerCLI,
				Exposure: reach.ExposureProxy, Verified: true},
		},
	}
	for req, want := range map[route.ModelID]route.ModelID{
		"gemini-3.8-flash":              "gemini-3-8-flash",
		"gemini-3.8-flash-high":         "gemini-3-8-flash",
		"gemini-4-carbon-high":          "gemini-4-carbon",
		"gemini-3.1-flash-lite-preview": "gemini-3-1-flash-lite",
	} {
		ov := route.Overlay{Agent: route.AgentGemini, Provider: route.ProviderAIGateway, Model: req}
		plan, err := Plan(Input{Overlay: ov, Inventory: inv, Table: tbl, Now: now})
		if err != nil || len(plan.Hops) != 1 || plan.Hops[0].Route.Model != want || plan.Hops[0].Route.Provider != route.ProviderAIGateway {
			t.Fatalf("Plan(%q) = (%+v, %v), want 1 hop on ai-gateway/%s", req, plan.Hops, err, want)
		}
	}
}

func aiGatewayWorkspaceInventory() reach.Inventory {
	profiles := []struct {
		id   route.ProfileID
		host string
		auth reach.AuthKind
	}{
		{"gw-dev", "https://dev.example", reach.AuthOAuth},
		{"gw-sp-dev", "https://dev.example", reach.AuthM2M},
		{"gw-qa", "https://qa.example", reach.AuthOAuth},
		{"gw-sp-qa", "https://qa.example", reach.AuthM2M},
		{"gw-prod", "https://prod.example", reach.AuthOAuth},
		{"gw-sp-prod", "https://prod.example", reach.AuthM2M},
	}
	inv := reach.Inventory{
		Schema: 1,
		Logins: map[route.LoginID]reach.LoginState{},
		Served: map[route.LoginID][]reach.ServedModel{},
	}
	for _, p := range profiles {
		login := route.ProviderAIGateway.Login(p.id)
		inv.Logins[login] = reach.LoginState{Login: login, Provider: route.ProviderAIGateway, Profile: p.id, HostURL: p.host, Auth: p.auth, Health: reach.HealthOK}
		inv.Served[login] = []reach.ServedModel{{ID: "claude-sonnet-5-5", Served: "system.ai.claude-sonnet-5-5", Wire: route.WireAnthropic, Task: "llm/v1/chat", Ready: true}}
		inv.Entries = append(inv.Entries, reach.ReachEntry{
			Agent: route.AgentClaude, Provider: route.ProviderAIGateway, Profile: p.id,
			Model: "claude-sonnet-5-5", Wire: route.WireAnthropic, Runner: route.RunnerCLI,
			Exposure: reach.ExposureProxy, Verified: true,
		})
	}
	return inv
}

func TestAIGatewayWorkspaceRotationAcrossDevQAProd(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	tbl, err := table.LoadJSON([]byte(`{"schema":1,"pool":"auto"}`))
	if err != nil {
		t.Fatal(err)
	}
	inv := aiGatewayWorkspaceInventory()
	sm, err := slots.NewManager(t.TempDir(), 4)
	if err != nil {
		t.Fatal(err)
	}
	ov := route.Overlay{Agent: route.AgentClaude, Provider: route.ProviderAIGateway, Model: "claude-sonnet-5-5", Fallback: route.FallbackAgents}
	plan, err := Plan(Input{Overlay: ov, Inventory: inv, Table: tbl, Slots: sm, Now: now})
	if err != nil || len(plan.Hops) != 6 {
		t.Fatalf("Plan() = (%d hops, %v), want 6 hops", len(plan.Hops), err)
	}
	for i := 0; i < 6; i += 2 {
		lead, partner := plan.Hops[i].Route.Login, plan.Hops[i+1].Route.Login
		if inv.Logins[lead].Auth != reach.AuthM2M || inv.Logins[partner].Auth != reach.AuthOAuth || inv.Logins[lead].HostURL != inv.Logins[partner].HostURL {
			t.Fatalf("pair %d = (%s, %s), want m2m then same-host oauth", i/2, lead, partner)
		}
		if plan.Hops[i].Route.Served != "system.ai.claude-sonnet-5-5" {
			t.Fatalf("hop %d Served = %q, want system.ai.claude-sonnet-5-5", i, plan.Hops[i].Route.Served)
		}
	}
	seenHosts := map[string]bool{}
	for step := range 3 {
		cur, err := Plan(Input{Overlay: ov, Inventory: inv, Table: tbl, Slots: sm, Now: now})
		if err != nil || len(cur.Hops) == 0 {
			t.Fatalf("step %d Plan() = (%+v, %v)", step, cur.Hops, err)
		}
		lead := cur.Hops[0].Route.Login
		if inv.Logins[lead].Auth != reach.AuthM2M || seenHosts[inv.Logins[lead].HostURL] {
			t.Fatalf("step %d lead = %s (host %s), expected unseen m2m workspace", step, lead, inv.Logins[lead].HostURL)
		}
		seenHosts[inv.Logins[lead].HostURL] = true
		slot, err := sm.Acquire(slots.Slot{Login: lead})
		if err != nil {
			t.Fatal(err)
		}
		_ = sm.Release(slot.ID)
	}
}

func geminiFailoverFixture() reach.Inventory {
	return reach.Inventory{
		Schema: 1,
		Logins: map[route.LoginID]reach.LoginState{
			"google·agy":        {Login: "google·agy", Provider: route.ProviderGoogle, Profile: "agy", Auth: reach.AuthCLI, Health: reach.HealthOK},
			"google·gemini-api": {Login: "google·gemini-api", Provider: route.ProviderGoogle, Profile: "gemini-api", Auth: reach.AuthKey, Health: reach.HealthOK},
			"ai-gateway·slot-a": {Login: "ai-gateway·slot-a", Provider: route.ProviderAIGateway, Profile: "slot-a", HostURL: "https://dev.example/ai-gateway", Auth: reach.AuthM2M, Health: reach.HealthOK},
		},
		Entries: []reach.ReachEntry{
			{Agent: route.AgentGemini, Provider: route.ProviderGoogle, Profile: "gemini-api", Model: "gemini-4-argon", Wire: route.WireGemini, Runner: route.RunnerCLI, Exposure: reach.ExposureProxy, Verified: true},
			{Agent: route.AgentGemini, Provider: route.ProviderGoogle, Profile: "agy", Model: "gemini-4-argon", Wire: route.WireGemini, Runner: route.RunnerCLI, Exposure: reach.ExposureRealCredential, Verified: true},
			{Agent: route.AgentGemini, Provider: route.ProviderAIGateway, Profile: "slot-a", Model: "gemini-4-argon", Wire: route.WireGemini, Runner: route.RunnerCLI, Exposure: reach.ExposureProxy, Verified: true},
			{Agent: route.AgentClaude, Provider: route.ProviderAIGateway, Profile: "slot-a", Model: "claude-sonnet-5-5", Wire: route.WireAnthropic, Runner: route.RunnerCLI, Exposure: reach.ExposureProxy, Verified: true},
		},
	}
}

func TestGeminiGoogleFailoverAndEndpointScopedAIGateway(t *testing.T) {
	now := time.Date(2026, 12, 12, 16, 0, 0, 0, time.UTC)
	tbl, err := table.LoadJSON([]byte(`{"schema":1,"pool":"auto","pins":{
		"gemini":{"agent":"gemini","provider":"google","profile":"agy","model":"gemini-4-argon","runner":"cli","effort":"high"},
		"claude":{"agent":"claude","provider":"anthropic","profile":"ultra","model":"claude-sonnet-5-5","runner":"cli","effort":"high"}
	}}`))
	if err != nil {
		t.Fatal(err)
	}
	inv := geminiFailoverFixture()
	p1, err := Plan(Input{Overlay: route.Overlay{Agent: route.AgentGemini, Provider: route.ProviderGoogle}, Inventory: inv, Table: tbl, Now: now})
	if err != nil || len(p1.Hops) != 1 || p1.Hops[0].Route.Profile != "agy" {
		t.Fatalf("healthy google Plan = (%+v, %v), want google·agy", p1.Hops, err)
	}
	qt, _ := quota.NewTracker("")
	_ = qt.RecordQuotaExhausted("google·agy", "gemini-4-argon", now.Add(time.Hour), now)
	p2, err := Plan(Input{Overlay: route.Overlay{Agent: route.AgentGemini, Provider: route.ProviderGoogle}, Inventory: inv, Table: tbl, Quota: qt, Now: now})
	if err != nil || len(p2.Hops) != 1 || p2.Hops[0].Route.Profile != "gemini-api" {
		t.Fatalf("agy-held google Plan = (%+v, %v), want google·gemini-api", p2.Hops, err)
	}
	_ = qt.RecordQuotaExhausted("google·gemini-api", "gemini-4-argon", now.Add(time.Hour), now)
	p3, err := Plan(Input{Overlay: route.Overlay{Agent: route.AgentGemini, Model: "gemini-4-argon", Pool: route.PoolDatabricks}, Inventory: inv, Table: tbl, Quota: qt, Now: now})
	if err != nil || len(p3.Hops) != 1 || p3.Hops[0].Route.Login != "ai-gateway·slot-a" {
		t.Fatalf("gemini AI Gateway fallback = (%+v, %v), want ai-gateway·slot-a", p3.Hops, err)
	}
	if pClaude, _ := Plan(Input{Overlay: route.Overlay{Agent: route.AgentClaude, Model: "claude-sonnet-5-5", Pool: route.PoolAuto}, Inventory: inv, Table: tbl, Now: now}); len(pClaude.Hops) != 0 {
		t.Fatalf("claude leaked onto AI Gateway in PoolAuto: %+v", pClaude.Hops)
	}
}
