package agent

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/router"
)

func withTestPiRow(tb testing.TB) {
	tb.Helper()
	addRow(Schema{Name: agentid.Pi, CLI: CLI{
		Binary:   agentid.Pi,
		Dialects: []string{providers.ProtocolAnthropic, providers.ProtocolResponses, providers.ProtocolOpenAI},
	}})
	tb.Cleanup(func() {
		rosterRows = slices.DeleteFunc(rosterRows, func(r Schema) bool { return r.Name == agentid.Pi })
	})
}

func tierPoolTestFixture(tb testing.TB) (*providers.Registry, *router.RouteTable, []Option) {
	tb.Helper()
	withTestPiRow(tb)
	reg := &providers.Registry{Providers: map[string]*providers.Provider{
		"anth": {Name: "anth", Provider: "anthropic", Protocol: providers.ProtocolAnthropic,
			BaseURL: "https://api.example.invalid", Models: map[string]string{models.Opus: "claude-opus-5-5"}},
		"ws-a": {Name: "ws-a", Provider: "databricks", Preset: providers.PresetDatabricks,
			Routes: map[string]string{
				providers.ProtocolAnthropic: "https://a.example.invalid/anthropic",
				providers.ProtocolResponses: "https://a.example.invalid/responses",
				providers.ProtocolOpenAI:    "https://a.example.invalid/openai",
			}},
		"ws-b": {Name: "ws-b", Provider: "databricks", Preset: providers.PresetDatabricks,
			Routes: map[string]string{
				providers.ProtocolAnthropic: "https://b.example.invalid/anthropic",
				providers.ProtocolResponses: "https://b.example.invalid/responses",
				providers.ProtocolOpenAI:    "https://b.example.invalid/openai",
			}},
		"gh-login": {Name: "gh-login", Provider: "github", Auth: providers.Auth{Login: agentid.Copilot}},
		"oc-hub":   {Name: "oc-hub", Provider: "opencode", Auth: providers.Auth{Login: agentid.OpenCode}},
		"goog-key": {Name: "goog-key", Provider: "google", Auth: providers.Auth{Login: agentid.Gemini}},
	}}
	table := &router.RouteTable{Rows: map[string]map[string]router.Cell{
		agentid.Claude:   {models.Opus: {Model: "claude-opus-5-5"}},
		agentid.Copilot:  {models.Opus: {Model: "claude-opus-5.5"}},
		agentid.OpenCode: {models.Opus: {Model: "opencode-go/kimi-k3.1-pro"}},
		agentid.Gemini:   {models.Opus: {Model: "gemini-4-argon"}},
	}}
	wsModels := []string{"databricks-claude-opus-5-5", "databricks-gpt-6-1-sol", "databricks-kimi-k3"}
	rows := []Option{
		{Agent: agentid.Claude, Provider: "anthropic", Profile: "anth", Ready: true},
		{Agent: agentid.Pi, Provider: "databricks", Profile: "ws-a", Ready: true, Models: wsModels},
		{Agent: agentid.Pi, Provider: "databricks", Profile: "ws-b", Ready: true, Models: wsModels},
		{Agent: agentid.Copilot, Provider: "github", Profile: "gh-login", Ready: true},
		{Agent: agentid.OpenCode, Provider: "opencode", Profile: "oc-hub", Ready: true},
		{Agent: agentid.Gemini, Provider: "google", Profile: "goog-key", Ready: true},
	}
	return reg, table, rows
}

func TestTierPoolHybridAndCrossVendorSpread(t *testing.T) {
	vaulttest.Use(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	reg, table, rows := tierPoolTestFixture(t)
	now := time.Now()
	pool := TierPool(reg, table, rows, "deep", PoolAuto, now)
	if len(pool) != 10 {
		t.Fatalf("deep auto pool = %d slots (%+v), want 10", len(pool), pool)
	}
	assertHybridRunners(t, pool)
	seen := map[string]int{}
	for i := range len(pool) {
		// Sequential dispatches outside the burst window rotate through every unique slot by LRU.
		slot, _, err := PickTierSlot(context.Background(), reg, table, rows, "deep", PoolAuto, now.Add(time.Duration(i)*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		seen[slot.Key()]++
	}
	if len(seen) != len(pool) {
		t.Fatalf("rotated unique slots = %d (%v), want %d", len(seen), seen, len(pool))
	}
	rows[2].Ready = false
	shrunk := TierPool(reg, table, rows, "deep", PoolAuto, now)
	if len(shrunk) != 7 || slices.ContainsFunc(shrunk, func(s TierSlot) bool { return s.Profile == "ws-b" }) {
		t.Fatalf("after dropping ws-b: pool = %d slots (%+v), want 7 without ws-b", len(shrunk), shrunk)
	}
}

func assertHybridRunners(t *testing.T, pool []TierSlot) {
	t.Helper()
	runners := map[string]string{}
	for _, s := range pool {
		runners[s.Key()] = s.Agent
	}
	want := map[string]string{
		"anth/claude-opus-5-5":             agentid.Claude,
		"gh-login/claude-opus-5.5":         agentid.Copilot,
		"oc-hub/opencode-go/kimi-k3.1-pro": agentid.OpenCode,
		"ws-a/databricks-claude-opus-5-5":  agentid.Pi,
		"ws-b/databricks-gpt-6-1-sol":      agentid.Pi,
	}
	for k, w := range want {
		if runners[k] != w {
			t.Fatalf("runner[%s] = %q, want %q (all=%v)", k, runners[k], w, runners)
		}
	}
}

func TestTierPoolGroups(t *testing.T) {
	vaulttest.Use(t)
	reg, table, rows := tierPoolTestFixture(t)
	now := time.Now()
	cases := []struct {
		group string
		want  int
		check func(TierSlot) bool
	}{
		{PoolClaude, 3, func(s TierSlot) bool { return !isHubSlot(s) && models.FamilyKind(s.Model) == models.FamilyClaude }},
		{PoolNative, 6, func(s TierSlot) bool { return !isHubSlot(s) && isFirstPartyModel(s.Model) }},
		{PoolHybrid, 2, func(s TierSlot) bool { return isHubSlot(s) && s.Agent != agentid.Pi }},
		{PoolDatabricks, 6, func(s TierSlot) bool { return s.Provider == providers.GroupDatabricks }},
		{PoolAuto, 10, func(TierSlot) bool { return true }},
	}
	for _, tc := range cases {
		pool := TierPool(reg, table, rows, "deep", tc.group, now)
		if len(pool) != tc.want || slices.ContainsFunc(pool, func(s TierSlot) bool { return !tc.check(s) }) {
			t.Errorf("group %q: got %d slots (%+v), want %d matching predicate", tc.group, len(pool), pool, tc.want)
		}
	}
	if isFirstPartyModel("gpt-oss-120b") || !isFirstPartyModel("databricks-gpt-6-1-sol") {
		t.Fatal("first-party filter must exclude gpt-oss and include gpt-sol")
	}
}

func TestTierPoolManualAgentFilter(t *testing.T) {
	vaulttest.Use(t)
	reg, table, rows := tierPoolTestFixture(t)
	now := time.Now()
	gem := TierPool(reg, table, rows, "deep", agentid.Gemini, now)
	if len(gem) != 1 || gem[0].Agent != agentid.Gemini || gem[0].Profile != "goog-key" {
		t.Fatalf("manual --agent gemini pool = %+v, want only goog-key on gemini", gem)
	}
	piOnly := TierPool(reg, table, rows, "deep", agentid.Pi, now)
	badPi := func(s TierSlot) bool { return s.Agent != agentid.Pi || s.Profile == "anth" || isHubSlot(s) }
	if len(piOnly) != 6 || slices.ContainsFunc(piOnly, badPi) {
		t.Fatalf("manual --agent pi pool = %d slots (%+v), want 6 proxy-routed pi slots", len(piOnly), piOnly)
	}
}

func TestTierPoolModelRoutesAuto(t *testing.T) {
	vaulttest.Use(t)
	reg, table, rows := tierPoolTestFixture(t)
	reg.Routing.ModelRoutes = map[string][]string{models.Opus: {"databricks:auto", "anthropic:auto"}}
	scoped := TierPool(reg, table, rows, "deep", PoolAuto, time.Now())
	other := func(s TierSlot) bool { return s.Provider != "databricks" && s.Provider != "anthropic" }
	if len(scoped) != 7 || slices.ContainsFunc(scoped, other) {
		t.Fatalf("modelRoutes databricks:auto+anthropic:auto pool = %d slots (%+v), want 7", len(scoped), scoped)
	}
}

func TestIsPoolAndDefaultPool(t *testing.T) {
	for _, name := range PoolNames {
		if !IsPool(name) {
			t.Fatalf("IsPool(%q) = false, want true", name)
		}
	}
	if IsPool("bogus") || IsPool(agentid.Codex) {
		t.Fatal("IsPool must reject unknown names and non-pool agents")
	}
	if providers.DefaultPool != PoolClaude {
		t.Fatalf("DefaultPool = %q, want %q", providers.DefaultPool, PoolClaude)
	}
}

func TestTierPoolSubscriptionFirstAndSpillover(t *testing.T) {
	vaulttest.Use(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	reg := &providers.Registry{Providers: map[string]*providers.Provider{
		"sub-row": {Name: "sub-row", Provider: "anthropic", Protocol: providers.ProtocolAnthropic,
			BaseURL: "https://sub.example.invalid", Models: map[string]string{models.Opus: "claude-opus-5-5"}},
		"dbx-row": {Name: "dbx-row", Provider: "databricks", Preset: providers.PresetDatabricks,
			Protocol: providers.ProtocolAnthropic, BaseURL: "https://dbx.example.invalid",
			Models: map[string]string{models.Opus: "databricks-claude-opus-5-5"}},
		"api-row": {Name: "api-row", Provider: "anthropic", Protocol: providers.ProtocolAnthropic,
			BaseURL: "https://api.example.invalid", Auth: providers.Auth{Type: providers.AuthKey},
			Models: map[string]string{models.Opus: "claude-opus-5-5"}},
	}}
	table := &router.RouteTable{Rows: map[string]map[string]router.Cell{
		agentid.Claude: {models.Opus: {Model: "claude-opus-5-5"}},
	}}
	rows := []Option{
		{Agent: agentid.Claude, Provider: "anthropic", Profile: "api-row", Billing: router.BillCredits, Ready: true},
		{Agent: agentid.Claude, Provider: "anthropic", Profile: "sub-row", Billing: router.BillSubscription, Ready: true},
		{Agent: agentid.Claude, Provider: "databricks", Profile: "dbx-row", Billing: router.BillCredits, Ready: true,
			Models: []string{"databricks-claude-opus-5-5"}},
	}
	now := time.Now()
	seen := map[string]int{}
	for range 4 {
		slot, _, err := PickTierSlot(context.Background(), reg, table, rows, "deep", PoolClaude, now)
		if err != nil || slot.Profile == "api-row" {
			t.Fatalf("with primary band ready: got (%+v, %v), must stay off api-row", slot, err)
		}
		seen[slot.Profile]++
	}
	if seen["sub-row"] != 2 || seen["dbx-row"] != 2 {
		t.Fatalf("primary band picks = %v, want sub-row=2 and dbx-row=2", seen)
	}
	rows[1].Ready, rows[2].Ready = false, false
	slot, _, err := PickTierSlot(context.Background(), reg, table, rows, "deep", PoolClaude, now)
	if err != nil || slot.Profile != "api-row" {
		t.Fatalf("after primary band off: got (%+v, %v), want api-row spillover", slot, err)
	}
}

func TestExclusivePoolScopeIsolation(t *testing.T) {
	vaulttest.Use(t)
	reg, table, rows := tierPoolTestFixture(t)
	modes := map[string]string{"databricks-ws-a": string(router.ModeExclusive)}
	// Starting on an exclusive workspace stays strictly on its rows; other providers are excluded.
	scope := providerScope(reg, modes, "ws-a")
	if !scope.stay || !slices.Equal(scope.rows(reg), []string{"ws-a"}) {
		t.Fatalf("on exclusive start: scope=%+v rows=%v, want stay [ws-a]", scope, scope.rows(reg))
	}
	// Starting on a non-exclusive profile drops the exclusive workspace so nothing leaks into it.
	scope = providerScope(reg, modes, "anth")
	if scope.stay || !slices.Equal(scope.rows(reg), []string{"ws-a"}) {
		t.Fatalf("off exclusive start: scope=%+v rows=%v, want drop [ws-a]", scope, scope.rows(reg))
	}
	// Pre-filtering options before TierPool allows clean tier step-down when an excluded profile owns the requested tier.
	anthExcl := providerScope(reg, map[string]string{"anthropic": string(router.ModeExclusive)}, "ws-a")
	scoped := filterScopeOptions(rows, reg, anthExcl)
	stepped := TierPool(reg, table, scoped, "frontier", PoolClaude, time.Now())
	if len(stepped) == 0 || stepped[0].Alias != models.Opus || slices.ContainsFunc(stepped, func(s TierSlot) bool { return s.Profile == "anth" }) {
		t.Fatalf("exclusive anthropic excluded before TierPool = %+v, want step-down to opus without anth", stepped)
	}
}

func TestTierPoolFrontierFableAvailability(t *testing.T) {
	vaulttest.Use(t)
	reg, table, rows := tierPoolTestFixture(t)
	rows[1].Models = nil // cold Databricks listing must still never emit Claude Fable
	rows[2].Models = []string{"databricks-gpt-6-2-astra", "databricks-claude-opus-5-5"}
	now := time.Now()
	nat := TierPool(reg, table, rows, "frontier", PoolClaude, now)
	if len(nat) != 1 || nat[0].Profile != "anth" || nat[0].Alias != models.Fable {
		t.Fatalf("claude frontier = %+v, want single Anthropic fable slot", nat)
	}
	fp := TierPool(reg, table, rows, "frontier", PoolNative, now)
	assertFrontierFirstParty(t, fp)
	rows[0].Ready = false // Anthropic disabled/unavailable: claude frontier steps down to opus on Databricks
	stepped := TierPool(reg, table, rows, "frontier", PoolClaude, now)
	if len(stepped) == 0 || stepped[0].Alias != models.Opus {
		t.Fatalf("claude frontier without Anthropic = %+v, want step-down to opus", stepped)
	}
}

func assertFrontierFirstParty(t *testing.T, fp []TierSlot) {
	t.Helper()
	if slices.ContainsFunc(fp, func(s TierSlot) bool {
		return s.Provider == "databricks" && models.FamilyKind(s.Model) == models.FamilyClaude
	}) {
		t.Fatalf("first-party frontier must never emit Databricks Claude Fable: %+v", fp)
	}
	if !slices.ContainsFunc(fp, func(s TierSlot) bool { return s.Profile == "anth" && s.Alias == models.Fable }) {
		t.Fatalf("first-party frontier missing Anthropic fable: %+v", fp)
	}
}

func BenchmarkTierPool(b *testing.B) {
	vaulttest.Use(b)
	reg, table, rows := tierPoolTestFixture(b)
	now := time.Now()
	for _, sel := range []string{PoolAuto, PoolNative, PoolClaude, PoolHybrid, PoolDatabricks, agentid.Pi} {
		b.Run(sel, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if len(TierPool(reg, table, rows, "deep", sel, now)) == 0 {
					b.Fatal("empty pool")
				}
			}
		})
	}
}

func BenchmarkPickTierSlotPeek(b *testing.B) {
	vaulttest.Use(b)
	b.Setenv("CLAUDE_CONFIG_DIR", b.TempDir())
	reg, table, rows := tierPoolTestFixture(b)
	now := time.Now()
	ctx := PeekContext(context.Background())
	b.ReportAllocs()
	for b.Loop() {
		if _, _, err := PickTierSlot(ctx, reg, table, rows, "deep", PoolAuto, now); err != nil {
			b.Fatal(err)
		}
	}
}
