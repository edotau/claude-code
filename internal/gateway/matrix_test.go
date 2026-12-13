package gateway

import (
	"context"
	"flag"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/provider/routing/pick"
	"github.com/edotau/claude-code/internal/provider/routing/quota"
	"github.com/edotau/claude-code/internal/provider/routing/table"
	"github.com/edotau/claude-code/internal/store/reachdb"
)

func seedTestReachDB(t *testing.T, checks ...reach.Check) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	reachCache.mu.Lock()
	reachCache.rows = nil
	reachCache.stamp = [2]fileStamp{}
	reachCache.mu.Unlock()
	if len(checks) == 0 {
		return dir
	}
	dbPath := filepath.Join(dir, "state", "providers", "reach.db")
	st, err := reachdb.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("reachdb.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	if err := st.PutAll(context.Background(), checks); err != nil {
		t.Fatalf("reachdb.PutAll: %v", err)
	}
	return dir
}

func testReachCheck(profile route.ProfileID, group reach.Group, model, served route.ModelID) reach.Check {
	ep := "https://dev.example/serving-endpoints"
	if group == reach.GroupGateway {
		ep = "https://dev.example/ai-gateway"
	}
	return reach.Check{
		Schema: reach.MatrixSchema,
		Cell: reach.Cell{
			Provider: route.ProviderDatabricks, Profile: profile, Host: "https://dev.example",
			Auth: reach.AuthM2M, Group: group, Model: model,
		},
		Served: served, Wire: route.WireAnthropic, Endpoint: ep,
		Status: reach.CheckOK, HTTPStatus: 200, CheckedAt: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
	}
}

func TestAdmitClaimed(t *testing.T) {
	plan := route.RoutePlan{Hops: []route.Hop{
		{N: 1, Role: route.HopLead, Route: route.Resolved{Profile: "dev"}},
		{N: 2, Role: route.HopSibling, Route: route.Resolved{Profile: "qa"}},
		{N: 3, Role: route.HopSibling, Route: route.Resolved{Profile: "prod"}},
	}}
	one, err := admitClaimed(plan, []route.ProfileID{"qa"})
	if err != nil || len(one.Hops) != 1 || one.Hops[0].Route.Profile != "qa" || one.Hops[0].N != 1 || one.Hops[0].Role != route.HopLead {
		t.Fatalf("admitClaimed(qa) = (%+v, %v)", one.Hops, err)
	}
	two, err := admitClaimed(plan, []route.ProfileID{"qa", "prod"})
	if err != nil || len(two.Hops) != 2 || two.Hops[0].N != 1 || two.Hops[1].N != 2 || two.Hops[0].Role != route.HopLead {
		t.Fatalf("admitClaimed(qa,prod) = (%+v, %v)", two.Hops, err)
	}
	if _, err := admitClaimed(plan, []route.ProfileID{"user-dev"}); err == nil {
		t.Fatal("admitClaimed(disjoint) = nil, want error")
	}
}

func TestRequireVerifiedAndLoadVerifiedCells(t *testing.T) {
	seedTestReachDB(t)
	if got := loadVerifiedCells(context.Background()); len(got) != 0 {
		t.Fatalf("missing store loadVerifiedCells = %v, want empty", got)
	}
	cells := []inventory.CellSpec{{Models: []route.ModelID{"claude-sonnet-5-5", "claude-haiku-5-5"}}}
	requireVerified(cells, route.ProviderAnthropic, "ultra", map[reach.CellID]bool{})
	if cells[0].RequireVerified {
		t.Fatal("requireVerified mutated non-Databricks cell")
	}
	seedTestReachDB(t, testReachCheck("qa", reach.GroupServing, "claude-sonnet-5-5", "databricks-claude-sonnet-5-5"))
	verified := loadVerifiedCells(context.Background())
	requireVerified(cells, route.ProviderDatabricks, "qa", verified)
	if !cells[0].RequireVerified || !cells[0].Verified["claude-sonnet-5-5"] || cells[0].Verified["claude-haiku-5-5"] {
		t.Fatalf("requireVerified = %+v, want only sonnet verified", cells[0].Verified)
	}
}

func TestAvailableModelsDatabricks(t *testing.T) {
	seedTestReachDB(t,
		testReachCheck("qa", reach.GroupGateway, "claude-sonnet-5-5", "system.ai.claude-sonnet-5-5"),
		testReachCheck("qa", reach.GroupServing, "claude-sonnet-5-5", "databricks-claude-sonnet-5-5"),
		testReachCheck("qa", reach.GroupGateway, "claude-fable-5-2-pre-efs-zdr", "system.ai.claude-fable-5-2-pre-efs-zdr"),
	)
	cell := reach.Cell{Provider: route.ProviderDatabricks, Profile: "qa", Group: reach.GroupServing, Model: "claude-sonnet-5-5"}.ID()
	target := &launch.Target{
		Route: route.Resolved{
			Provider: route.ProviderDatabricks, Profile: "qa", Login: route.ProviderDatabricks.Login("qa"),
			Model: "claude-sonnet-5-5", Served: "databricks-claude-sonnet-5-5", CLIModel: "databricks-claude-sonnet-5-5",
		},
		Cells: []reach.CellID{cell},
	}
	got, err := availableModels(context.Background(), target)
	want := []string{"databricks-claude-sonnet-5-5", "system.ai.claude-fable-5-2-pre-efs-zdr"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("availableModels(dbx) = (%v, %v), want %v", got, err, want)
	}
	gwTarget := &launch.Target{
		Route: route.Resolved{
			Provider: route.ProviderDatabricks, Profile: "qa", Login: route.ProviderDatabricks.Login("qa"),
			Surface: route.SurfaceGateway, Model: "claude-sonnet-5-5",
			Served: "system.ai.claude-sonnet-5-5", CLIModel: "system.ai.claude-sonnet-5-5",
		},
		Cells: []reach.CellID{cell},
	}
	if gwList, err := availableModels(context.Background(), gwTarget); err != nil || !slices.Contains(gwList, "system.ai.claude-sonnet-5-5") {
		t.Fatalf("availableModels(dbx gateway dual-served) = (%v, %v), want system.ai.claude-sonnet-5-5 admitted", gwList, err)
	}
	target.Route.Model, target.Route.Served, target.Route.CLIModel = "claude-opus-5-5", "databricks-claude-opus-5-5", "databricks-claude-opus-5-5"
	if _, err := availableModels(context.Background(), target); err == nil {
		t.Fatal("availableModels(unlisted claude model) = nil, want refusal")
	}
}

func TestAnthropicPicks(t *testing.T) {
	dir := seedTestReachDB(t)
	login := route.ProviderAnthropic.Login("ultra")
	if _, err := anthropicPicks(login); err == nil {
		t.Fatal("anthropicPicks(no cache) = nil, want D3 refusal")
	}
	cachePath := filepath.Join(dir, "state", "providers", "served-cache.json")
	sc := inventory.NewServedCache(cachePath, 0)
	if err := sc.Put(string(login), []reach.ServedModel{
		{ID: "claude-opus-4-1", Served: "claude-opus-4-1", Ready: true},
		{ID: "claude-opus-5", Served: "claude-opus-5", Ready: true},
		{ID: "claude-opus-5-5", Served: "claude-opus-5-5", Ready: true},
	}, time.Now().UTC()); err != nil {
		t.Fatalf("ServedCache.Put: %v", err)
	}
	picks, err := anthropicPicks(login)
	if err != nil || len(picks) != 2 || picks[0].plain != "claude-opus-5" || picks[1].plain != "claude-opus-5-5" {
		t.Fatalf("anthropicPicks(cached) = (%+v, %v), want newest 2 opus versions", picks, err)
	}
}

func TestVerifiedRowsStampReload(t *testing.T) {
	ctx := context.Background()
	dir := seedTestReachDB(t, testReachCheck("qa", reach.GroupServing, "claude-sonnet-5-5", "databricks-claude-sonnet-5-5"))
	first, err := verifiedRows(ctx)
	if err != nil {
		t.Fatalf("verifiedRows(1): %v", err)
	}
	second, err := verifiedRows(ctx)
	if err != nil || first != second {
		t.Fatalf("verifiedRows(2) did not reuse snapshot pointer")
	}
	dbPath := filepath.Join(dir, "state", "providers", "reach.db")
	st, err := reachdb.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reachdb.Open(2): %v", err)
	}
	if err := st.Put(ctx, testReachCheck("qa", reach.GroupServing, "claude-haiku-5-5", "databricks-claude-haiku-5-5")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	_ = st.Close()
	next := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(dbPath, next, next)
	third, err := verifiedRows(ctx)
	if err != nil || third == first || len(third.checks) != 2 {
		t.Fatalf("verifiedRows(after update) = (%d rows, same=%v, err=%v), want 2 rows reloaded", len(third.checks), third == first, err)
	}
}

func TestPlanOrWidenRespectsExplicitProfile(t *testing.T) {
	dir := seedTestReachDB(t, testReachCheck("dev", reach.GroupServing, "gpt-5-mini", "databricks-gpt-5-mini"))
	rf := ResolveFlags{
		Provider:  string(route.ProviderDatabricks),
		Profile:   "qa",
		Model:     "gpt-5-mini",
		VaultPath: filepath.Join(dir, "no-vault.db"),
	}
	plan, _ := PlanOrWiden(context.Background(), route.AgentCodex, rf)
	if len(plan.Hops) != 0 {
		t.Fatalf("PlanOrWiden(--profile qa unverified) widened to %+v, want 0 hops", plan.Hops)
	}
}

func TestLaunchHold(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	login := route.ProviderDatabricks.Login("qa")
	qt, err := quota.NewTracker(filepath.Join(t.TempDir(), "quota.json"))
	if err != nil {
		t.Fatalf("quota.NewTracker: %v", err)
	}
	if err := qt.Record429(login, "claude-sonnet-5-5", nil, now); err != nil {
		t.Fatalf("Record429: %v", err)
	}
	tbl, _ := table.LoadJSON([]byte(`{"schema":1,"pool":"auto"}`))
	in := pick.Input{
		Overlay: route.Overlay{Agent: route.AgentClaude, Provider: route.ProviderDatabricks, Profile: "qa", Model: "claude-sonnet-5-5"},
		Inventory: reach.Inventory{Schema: 1, Entries: []reach.ReachEntry{{
			Agent: route.AgentClaude, Provider: route.ProviderDatabricks, Profile: "qa",
			Model: "claude-sonnet-5-5", Wire: route.WireAnthropic, Runner: route.RunnerCLI,
			Exposure: reach.ExposureProxy, Verified: true,
		}}},
		Table: tbl, Quota: qt, Now: now,
	}
	initial, _ := pick.Plan(in)
	if len(initial.Hops) != 0 {
		t.Fatalf("initial plan should be blocked by quota, got %+v", initial.Hops)
	}
	if got := launchHold(initial); !strings.Contains(got, string(login)) || !strings.Contains(got, "cooldown") {
		t.Fatalf("launchHold(quota) = %q, want the held login %s and its cooldown", got, login)
	}
	nonQuota := route.RoutePlan{Skipped: []route.SkipReason{{Gate: "login", Reason: "unconfigured"}}}
	if got := launchHold(nonQuota); got != "" {
		t.Fatalf("launchHold(non-quota) = %q, want empty", got)
	}
}

func TestAIGatewayPoolAndVerifiedLookup(t *testing.T) {
	gwCheck := testReachCheck("dev", reach.GroupGateway, "gemini-4-carbon", "system.ai.gemini-4-carbon")
	gwCheck.Wire = route.WireGemini
	gwCheck.Endpoint = "https://dev.example/ai-gateway/gemini/v1beta"
	seedTestReachDB(t, testReachCheck("dev", reach.GroupServing, "claude-sonnet-5-5", "databricks-claude-sonnet-5-5"), gwCheck)
	verified := loadVerifiedCells(context.Background())
	if !isAIGatewayVerified(verified, "dev", "gemini-4-carbon") {
		t.Fatal("expected dev/gemini-4-carbon to verify from databricks gateway row")
	}
	if isAIGatewayVerified(verified, "dev", "claude-sonnet-5-5") {
		t.Fatal("serving-only model should not verify on ai-gateway")
	}
	tbl, _ := table.LoadJSON([]byte(`{"schema":1,"pool":"databricks"}`))
	in := pick.Input{
		Overlay: route.Overlay{Agent: route.AgentClaude, Pool: route.PoolDatabricks, Model: "gemini-4-carbon"},
		Inventory: reach.Inventory{Schema: 1, Entries: []reach.ReachEntry{{
			Agent: route.AgentClaude, Provider: route.ProviderAIGateway, Profile: "gw-dev",
			Model: "gemini-4-carbon", Wire: route.WireGemini, Runner: route.RunnerPi,
			Exposure: reach.ExposureProxy, Verified: true,
		}}},
		Table: tbl, Now: time.Now().UTC(),
	}
	if plan, err := pick.Plan(in); err != nil || len(plan.Hops) != 1 || plan.Hops[0].Route.Surface != route.SurfaceGateway {
		t.Fatalf("PoolDatabricks plan = (%+v, %v), want an available gateway hop", plan.Hops, err)
	}
	in.Overlay = route.Overlay{Agent: route.AgentClaude, Provider: route.ProviderAIGateway, Model: "gemini-4-carbon"}
	plan, err := pick.Plan(in)
	if err != nil || len(plan.Hops) != 1 || plan.Hops[0].Route.Provider != route.ProviderAIGateway || plan.Hops[0].Route.Profile != "gw-dev" {
		t.Fatalf("ProviderAIGateway plan = (%+v, %v), want 1 hop on gw-dev", plan.Hops, err)
	}
}

func TestLaunchProfileAllowedRespectsAuthAndAccount(t *testing.T) {
	reg, err := registry.Load(nil, []byte(`{"schema":1,"providers":{"ai-gateway":{
		"id":"ai-gateway","name":"AI Gateway","surface":"gateway","wire":"anthropic",
		"endpoint":{"base_url":"https://{host}/ai-gateway","wire_paths":{"anthropic":"/anthropic"}},
		"auth":{"kind":"oauth"},"billing":"api",
		"profiles":{
			"gw-dev":{"id":"gw-dev","provider":"ai-gateway","account":"user@example","auth":{"kind":"oauth"}},
			"gw-sp-qa":{"id":"gw-sp-qa","provider":"ai-gateway","account":"sp-qa","auth":{"kind":"m2m"}},
			"gw-off":{"id":"gw-off","provider":"ai-gateway","disabled":true,"auth":{"kind":"m2m"}}
		}
	}}}`))
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	if launchProfileAllowed(reg, route.ProviderAIGateway, "gw-dev", launchFlags{auth: "m2m"}) {
		t.Fatal("oauth profile admitted under --auth m2m")
	}
	if !launchProfileAllowed(reg, route.ProviderAIGateway, "gw-sp-qa", launchFlags{auth: "m2m"}) {
		t.Fatal("m2m profile rejected under --auth m2m")
	}
	if launchProfileAllowed(reg, route.ProviderAIGateway, "gw-off", launchFlags{auth: "m2m"}) {
		t.Fatal("disabled profile admitted")
	}
	if !launchProfileAllowed(reg, route.ProviderAIGateway, "gw-sp-qa", launchFlags{account: "sp-qa"}) ||
		launchProfileAllowed(reg, route.ProviderAIGateway, "gw-dev", launchFlags{account: "sp-qa"}) {
		t.Fatal("--account filter did not isolate matching profile")
	}
}

func TestSkipFreshHonoredInSubsetAndBypassedByAll(t *testing.T) {
	now := time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)
	okCell := reach.Cell{
		Provider: route.ProviderDatabricks, Profile: "dev", Auth: reach.AuthM2M,
		Group: reach.GroupServing, Model: "claude-sonnet-5-5",
	}
	transientFailCell := reach.Cell{
		Provider: route.ProviderDatabricks, Profile: "dev", Auth: reach.AuthM2M,
		Group: reach.GroupServing, Model: "claude-haiku-5-5",
	}
	unserved404Cell := reach.Cell{
		Provider: route.ProviderDatabricks, Profile: "dev", Auth: reach.AuthM2M,
		Group: reach.GroupGateway, Model: "grok-4-6",
	}
	staleCell := reach.Cell{
		Provider: route.ProviderDatabricks, Profile: "dev", Auth: reach.AuthM2M,
		Group: reach.GroupGateway, Model: "claude-sonnet-5-5",
	}
	stored := []reach.Check{
		{Cell: okCell, Status: reach.CheckOK, HTTPStatus: 200, CheckedAt: now.Add(-2 * time.Hour)},
		{Cell: transientFailCell, Status: reach.CheckFail, HTTPStatus: 429, CheckedAt: now.Add(-1 * time.Hour)},
		{Cell: unserved404Cell, Status: reach.CheckFail, HTTPStatus: 404, CheckedAt: now.Add(-2 * time.Hour)},
		{Cell: staleCell, Status: reach.CheckOK, HTTPStatus: 200, CheckedAt: now.Add(-8 * 24 * time.Hour)},
	}
	counts := map[string]*callCounts{}
	skip := skipFresh(discoverOpts{mode: discoverSubset}, stored, counts, now)
	if skip == nil || !skip(okCell) || !skip(unserved404Cell) || skip(transientFailCell) || skip(staleCell) {
		t.Fatal("skipFresh(subset) should skip fresh CheckOK + fresh 404, and re-probe transient 429 + stale cells")
	}
	if got := counts["databricks·dev"]; got == nil || got.skipped != 2 {
		t.Fatalf("counts = %+v, want skipped=2", got)
	}
	if skipFresh(discoverOpts{mode: discoverSubset, all: true}, stored, counts, now) != nil {
		t.Fatal("skipFresh(--all) must return nil")
	}
}

func TestResolveDiscoverModeAndCountsMerge(t *testing.T) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	mode := fs.String("mode", discoverSubset, "")
	full := fs.Bool("full", false, "")
	_ = fs.Parse([]string{"--full"})
	if got, err := resolveDiscoverMode(fs, *mode, *full); err != nil || got != discoverFull {
		t.Fatalf("resolveDiscoverMode(--full) = (%q, %v), want full", got, err)
	}
	_ = fs.Parse([]string{"--full", "--mode", "subset"})
	if _, err := resolveDiscoverMode(fs, *mode, *full); err == nil {
		t.Fatal("resolveDiscoverMode(--full --mode subset) = nil, want conflict error")
	}

	dst := map[string]*callCounts{"databricks·dev": {called: 3, skipped: 2}}
	mergeCallCounts(dst, map[string]*callCounts{"databricks·dev": {called: 4, skipped: 5}})
	if got := dst["databricks·dev"]; got.called != 7 || got.skipped != 7 {
		t.Fatalf("mergeCallCounts = %+v, want called=7 skipped=7", got)
	}
}

func seedUnifiedWorkspaceInventory(t *testing.T) (*registry.Registry, *models.Catalog, reach.Inventory) {
	t.Helper()
	srvCheck := testReachCheck("dev", reach.GroupServing, "claude-sonnet-5-5", "databricks-claude-sonnet-5-5")
	gwLegacy := reach.Check{
		Schema: reach.MatrixSchema,
		Cell: reach.Cell{
			Provider: route.ProviderDatabricks, Profile: "dev", Group: reach.GroupGateway,
			Model: "claude-sonnet-5-5", Host: "https://dev.example", Auth: reach.AuthM2M,
		},
		Served: "system.ai.claude-sonnet-5-5", Wire: route.WireAnthropic,
		Endpoint: "https://dev.example/ai-gateway/anthropic/v1/messages", Status: reach.CheckOK,
		HTTPStatus: 200, CheckedAt: time.Now().UTC(),
	}
	dir := seedTestReachDB(t, srvCheck, gwLegacy)
	clearOverlayCache()
	reg, err := registry.Load(assets.ProviderDefaults(), []byte(`{"schema":1,"providers":{"databricks":{
		"id":"databricks","profiles":{"dev":{
			"id":"dev","provider":"databricks","workspace_host":"https://dev.example",
			"auth":{"kind":"oauth","m2m":{"client_id":"sp-client","client_secret_ref":"@secret:DATABRICKS_DEV_M2M"},"u2m":{"secret_ref":"@secret:DATABRICKS_DEV_OAUTH"}}
		}}
	}}}`))
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	cat, err := models.LoadJSON(assets.ModelDefaults())
	if err != nil {
		t.Fatalf("models.LoadJSON: %v", err)
	}
	inv, err := buildGatewayInventory(
		context.Background(), "", reg, cat, filepath.Join(dir, "state", "providers"),
		time.Now().UTC(), inventoryFilter{agent: route.AgentClaude},
	)
	if err != nil {
		t.Fatalf("buildGatewayInventory: %v", err)
	}
	return reg, cat, inv
}

func TestUnifiedWorkspaceExpandsPrincipalsAndSurfaces(t *testing.T) {
	reg, cat, inv := seedUnifiedWorkspaceInventory(t)
	tbl, _ := table.LoadJSON([]byte(`{"schema":1,"pool":"databricks"}`))
	planSrv, err := pick.Plan(pick.Input{
		Overlay:   route.Overlay{Agent: route.AgentClaude, Pool: route.PoolDatabricks, Model: "claude-sonnet-5-5", Fallback: route.FallbackAgents},
		Inventory: inv, Catalog: cat, Table: tbl, Now: time.Now().UTC(),
	})
	if err != nil || len(planSrv.Hops) < 2 {
		t.Fatalf("PoolDatabricks plan = (%+v, %v), want [m2m, oauth] serving hops", planSrv.Hops, err)
	}
	StampRoutePlan(reg, &planSrv)
	if planSrv.Hops[0].Route.PrincipalAuth() != "m2m" || planSrv.Hops[0].Route.Surface != route.SurfaceServing ||
		planSrv.Hops[0].Route.Served != "databricks-claude-sonnet-5-5" || planSrv.Hops[1].Route.PrincipalAuth() != "oauth" {
		t.Fatalf("PoolDatabricks hops = %+v, want m2m serving first then oauth serving", planSrv.Hops)
	}

	planGW, err := pick.Plan(pick.Input{
		Overlay:   route.Overlay{Agent: route.AgentClaude, Pool: route.PoolAIGateway, Model: "claude-sonnet-5-5"},
		Inventory: inv, Catalog: cat, Table: tbl, Now: time.Now().UTC(),
	})
	if err != nil || len(planGW.Hops) == 0 {
		t.Fatalf("PoolAIGateway plan = (%+v, %v), want gateway hop", planGW.Hops, err)
	}
	StampRoutePlan(reg, &planGW)
	if planGW.Hops[0].Route.Provider != route.ProviderDatabricks ||
		planGW.Hops[0].Route.Surface != route.SurfaceGateway ||
		planGW.Hops[0].Route.Served != "system.ai.claude-sonnet-5-5" ||
		planGW.Hops[0].Route.PrincipalAuth() != "m2m" {
		t.Fatalf("PoolAIGateway hop[0] = %+v, want databricks/dev/m2m/gateway/system.ai.claude-sonnet-5-5", planGW.Hops[0].Route)
	}
}

func TestDatabricksUnifiedPoolTierRotation(t *testing.T) {
	cat, err := LoadModelCatalog(nil)
	if err != nil {
		t.Fatalf("LoadModelCatalog: %v", err)
	}
	tbl, err := table.LoadJSON(assets.RoutingDefaults())
	if err != nil {
		t.Fatalf("table.LoadJSON: %v", err)
	}
	inv := reach.Inventory{Schema: 1, Entries: []reach.ReachEntry{
		{Agent: route.AgentCodex, Provider: route.ProviderDatabricks, Profile: "dev", Auth: reach.AuthM2M, Surface: route.SurfaceServing,
			Model: "gpt-5-4-mini", Wire: route.WireResponses, Runner: route.RunnerPi, Exposure: reach.ExposureProxy, Verified: true},
		{Agent: route.AgentCodex, Provider: route.ProviderDatabricks, Profile: "qa", Auth: reach.AuthOAuth, Surface: route.SurfaceServing,
			Model: "gpt-5-4-mini", Wire: route.WireResponses, Runner: route.RunnerPi, Exposure: reach.ExposureProxy, Verified: true},
		{Agent: route.AgentCodex, Provider: route.ProviderDatabricks, Profile: "dev", Auth: reach.AuthOAuth, Surface: route.SurfaceGateway,
			Model: "gpt-5-mini", Wire: route.WireResponses, Runner: route.RunnerPi, Exposure: reach.ExposureProxy, Verified: true},
	}}
	plan, err := pick.Plan(pick.Input{
		Overlay: route.Overlay{
			Agent: route.AgentCodex, Pool: route.PoolDatabricks, Fallback: route.FallbackPool, Tier: route.TierFast,
		},
		Inventory: inv, Catalog: cat, Table: tbl, Now: time.Now().UTC(),
	})
	if err != nil || len(plan.Hops) != 3 {
		t.Fatalf("unified tier plan = (%+v, err=%v), want 3 hops across profiles/principals/surfaces", plan.Hops, err)
	}
	if plan.Hops[0].Route.Surface != route.SurfaceServing || plan.Hops[0].Route.PrincipalAuth() != "m2m" {
		t.Fatalf("hop[0] = %+v, want m2m serving lead", plan.Hops[0].Route)
	}
	if !slices.ContainsFunc(plan.Hops, func(h route.Hop) bool {
		return h.Route.Profile == "dev" && h.Route.Surface == route.SurfaceGateway && h.Route.Model == "gpt-5-mini"
	}) {
		t.Fatalf("expected dev-only gateway gpt-5-mini fallback hop in %+v", plan.Hops)
	}
}
