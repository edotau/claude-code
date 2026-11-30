package agent

import (
	"cmp"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/router"
	"github.com/edotau/claude-code/internal/routing/served"
)

// A fresh listing with nothing ready must stay distinguishable from an own-catalog row in JSON.
func TestOptionModelsJSON(t *testing.T) {
	for _, tc := range []struct {
		models []string
		want   string
	}{{nil, `"models":null`}, {[]string{}, `"models":[]`}} {
		b, err := json.Marshal(Option{Agent: "claude", Models: tc.models})
		if err != nil || !strings.Contains(string(b), tc.want) {
			t.Fatalf("Marshal(models=%#v) = %s, %v; want %s", tc.models, b, err, tc.want)
		}
	}
}

// A Databricks-arm constraint leaves only Databricks rows, and a model's route list orders and holds them.
func TestFilterOptionsAndModelRows(t *testing.T) {
	rows := []Option{
		{Agent: "claude", Provider: "anthropic", Profile: "ultra", Billing: "subscription", Ready: true},
		{Agent: "claude", Provider: "databricks", Profile: "dev", Ready: true, Models: []string{"databricks-claude-opus-4-8"}},
		{Agent: "claude", Provider: "databricks", Profile: "qa", Ready: true, Models: []string{}},
	}
	got := FilterOptions(rows, Constraints{Provider: "databricks"})
	if len(got) != 2 || got[0].Profile != "dev" {
		t.Fatalf("databricks arm = %+v", got)
	}
	routes := []string{"databricks:auto", "anthropic:ultra"}
	if got := ModelRows(rows, "opus", routes); len(got) != 2 || got[0].Profile != "dev" || got[1].Profile != "ultra" {
		t.Fatalf("ModelRows = %+v", got)
	}
	heldRows := slices.Clone(rows)
	heldRows[0].Held = []string{"opus"}
	listed := func(hold string) []Option {
		return []Option{{Provider: "databricks", Profile: "dev", Ready: true, Models: []string{"databricks-claude-opus-4-8"}, Held: []string{hold}}}
	}
	own := []Option{{Provider: "anthropic", Profile: "ultra", Ready: true, Held: []string{"claude-opus-4-8"}}}
	for _, c := range []struct {
		name   string
		rows   []Option
		routes []string
		want   int
	}{
		{"alias hold drops the row", heldRows, routes, 1},
		{"auto plus concrete dedupes", heldRows, []string{"databricks:auto", "databricks:dev"}, 1},
		{"version hold on listed row", listed("databricks-claude-opus-4-8"), []string{"databricks:auto"}, 0},
		{"alias hold on listed row", listed("opus"), []string{"databricks:auto"}, 0},
		{"version hold keeps own-catalog family", own, []string{"anthropic:ultra"}, 1},
	} {
		if got := ModelRows(c.rows, "opus", c.routes); len(got) != c.want {
			t.Errorf("%s: ModelRows = %+v, want %d", c.name, got, c.want)
		}
	}
}

func TestFilterOptionsBranches(t *testing.T) {
	rows := []Option{
		{Provider: "anthropic", Profile: "ultra", Billing: router.BillCredits, Ready: true},
		{Provider: "anthropic", Profile: "pro", Billing: "subscription", Ready: true},
		{Provider: "databricks", Profile: "dev", Ready: false},
	}
	if got := FilterOptions(rows, Constraints{Profile: "pro"}); len(got) != 1 || got[0].Profile != "pro" {
		t.Fatalf("profile = %+v", got)
	}
	if got := FilterOptions(rows, Constraints{NoMetered: true}); len(got) != 2 {
		t.Fatalf("no metered = %+v", got)
	}
	if got := FilterOptions(rows, Constraints{Fence: &route.Fence{Profiles: []string{"pro"}}}); len(got) != 1 || got[0].Profile != "pro" {
		t.Fatalf("fence = %+v", got)
	}
	if got := ModelRows(rows, "opus", []string{"databricks:auto"}); len(got) != 0 {
		t.Fatalf("not-ready row = %+v", got)
	}
}

func TestAliasRoutes(t *testing.T) {
	vaulttest.Use(t)
	reg := routeRegistry(t)
	reg.Providers["local"] = &providers.Provider{Name: "local", Options: providers.Options{LastResort: true}}
	own := []Option{
		{Provider: "openai", Profile: "openai"},
		{Provider: "magnitude", Profile: "local", Billing: router.BillSubscription},
		{Provider: "openai", Profile: "chatgpt", Billing: router.BillSubscription},
		{Provider: "databricks", Profile: "dev", Billing: router.BillCredits},
	}
	id, _, ok := models.Resolve(models.Opus)
	if !ok {
		t.Fatal("opus has no canonical model")
	}
	for _, tc := range []struct {
		name   string
		routes map[string][]string
		want   []string
	}{
		{"explicit wins", map[string][]string{"opus": {"databricks:dev", "openai:chatgpt"}, id: {"openai:openai"}}, []string{"databricks:dev", "openai:chatgpt"}},
		{"canonical backs alias", map[string][]string{id: {"openai:openai", "openai:chatgpt"}}, []string{"openai:openai", "openai:chatgpt"}},
		{"empty alias uses canonical", map[string][]string{"opus": {}, id: {"databricks:dev"}}, []string{"databricks:dev"}},
		{"implicit flat first without local", nil, []string{"openai:chatgpt", "openai:openai", "databricks:dev"}},
		{"explicit local allowed", map[string][]string{"opus": {"magnitude:local"}}, []string{"magnitude:local"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg.Routing.ModelRoutes = tc.routes
			if got := aliasRoutes(reg, models.Opus, own); !slices.Equal(got, tc.want) {
				t.Fatalf("aliasRoutes = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestResolveTierRouteOrder(t *testing.T) {
	vaulttest.Use(t)
	reg := routeRegistry(t)
	reg.Routing.ModelRoutes = map[string][]string{"opus": {"invalid", "openai:openai", "openai:auto", "openai:openai"}}
	table := &router.RouteTable{Rows: map[string]map[string]router.Cell{"codex": {"opus": {Model: "opus"}}}}
	for _, tc := range []struct {
		name, agent  string
		ready        bool
		models, held []string
		want         string
	}{
		{"route order beats input order", "codex", true, nil, nil, "openai"},
		{"wrong agent cannot shadow", "claude", true, nil, nil, "chatgpt"},
		{"not ready cannot shadow", "codex", false, nil, nil, "chatgpt"},
		{"own catalog held", "codex", true, nil, []string{"opus"}, "chatgpt"},
		{"empty listing is unserved", "codex", true, []string{}, nil, "chatgpt"},
		{"listed family held", "codex", true, []string{"claude-opus-4-8"}, []string{"opus"}, "chatgpt"},
		{"listed version held", "codex", true, []string{"claude-opus-4-8"}, []string{"claude-opus-4-8"}, "chatgpt"},
		{"listed family serves", "codex", true, []string{"claude-opus-4-8"}, nil, "openai"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := []Option{
				{Agent: "codex", Provider: "openai", Profile: "chatgpt", Ready: true},
				{Agent: tc.agent, Provider: "openai", Profile: "openai", Ready: tc.ready, Models: tc.models, Held: tc.held},
			}
			got, err := ResolveTier(reg, table, rows, TierQuery{Agent: "codex", Tier: "deep"}, time.Now())
			if err != nil || got.Profile != tc.want || got.Alias != "opus" || got.Model != "opus" || got.Effort != "high" || got.Note != "" {
				t.Fatalf("ResolveTier = %+v, %v; want %s/opus/high without step", got, err, tc.want)
			}
		})
	}
}

func TestResolveTierStepping(t *testing.T) {
	vaulttest.Use(t)
	reg := routeRegistry(t)
	reg.Routing.ModelRoutes = nil
	table := &router.RouteTable{Rows: map[string]map[string]router.Cell{"codex": {
		"fable": {Model: "fable"}, "opus": {Model: "opus"}, "sonnet": {Model: "sonnet"}, "haiku": {Model: "haiku"},
	}}}
	fullID := map[string]string{"fable": "claude-fable-5.2"} // the catalog expands only the fable alias
	for _, tc := range []struct {
		name, tier, want, effort string
		available                []string
		note                     string
	}{
		{"anchor first", "standard", "sonnet", "medium", []string{"opus", "sonnet", "haiku"}, ""},
		{"nearest down", "deep", "sonnet", "medium", []string{"fable", "sonnet", "haiku"}, "no ready codex row serves tier deep, so it runs at standard"},
		{"down before up", "standard", "haiku", "low", []string{"opus", "haiku"}, "no ready codex row serves tier standard, so it runs at fast"},
		{"nearest up", "fast", "sonnet", "medium", []string{"fable", "opus", "sonnet"}, "no ready codex row serves tier fast, so it runs at standard"},
		{"up to frontier", "standard", "fable", "high", []string{"fable"}, "no ready codex row serves tier standard, so it runs at frontier"},
		{"frontier steps down", "frontier", "opus", "high", []string{"opus", "sonnet"}, "no ready codex row serves tier frontier, so it runs at deep"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := []Option{{Agent: "codex", Provider: "openai", Profile: "chatgpt", Ready: true, Models: tc.available}}
			got, err := ResolveTier(reg, table, rows, TierQuery{Agent: "codex", Tier: tc.tier}, time.Now())
			if err != nil || got.Profile != "chatgpt" || got.Alias != tc.want || got.Model != cmp.Or(fullID[tc.want], tc.want) || got.Effort != tc.effort || got.Note != tc.note {
				t.Fatalf("ResolveTier = %+v, %v; want %s/%s, note %q", got, err, tc.want, tc.effort, tc.note)
			}
		})
	}
}

func TestResolveTierEffort(t *testing.T) {
	vaulttest.Use(t)
	reg := routeRegistry(t)
	reg.Routing.ModelRoutes = nil
	for _, tc := range []struct{ name, agent, cell, query, want string }{
		{"tier default", "codex", "", "", "medium"},
		{"cell default", "codex", "low", "", "low"},
		{"auto uses cell", "codex", "low", "auto", "low"},
		{"auto uses tier", "codex", "", "auto", "medium"},
		{"explicit overrides cell", "codex", "low", "high", "high"},
		{"explicit clamps down", "codex", "low", "max", "xhigh"},
		{"cell clamps down", "codex", "max", "auto", "xhigh"},
		{"explicit clamps up", "claude", "high", "minimal", "low"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			table := &router.RouteTable{Rows: map[string]map[string]router.Cell{tc.agent: {"sonnet": {Model: "sonnet", Effort: tc.cell}}}}
			rows := []Option{{Agent: tc.agent, Provider: "openai", Profile: "chatgpt", Ready: true}}
			got, err := ResolveTier(reg, table, rows, TierQuery{Agent: tc.agent, Tier: "standard", Effort: tc.query}, time.Now())
			if err != nil || got.Effort != tc.want || got.Alias != "sonnet" || got.Note != "" {
				t.Fatalf("ResolveTier = %+v, %v; want sonnet effort %q without step", got, err, tc.want)
			}
		})
	}
}

func TestResolveTierFailures(t *testing.T) {
	vaulttest.Use(t)
	reg := routeRegistry(t)
	reg.Routing.ModelRoutes = nil
	reg.Providers["local"] = &providers.Provider{Name: "local", Options: providers.Options{LastResort: true}}
	table := &router.RouteTable{Rows: map[string]map[string]router.Cell{"codex": {"sonnet": {Model: "sonnet"}}}}
	for _, tc := range []struct {
		name, tier string
		rows       []Option
		want       string
	}{
		{"unknown tier before readiness", "bogus", nil, `unknown tier "bogus"`},
		{"no rows", "standard", nil, "codex has no ready row"},
		{"other agent only", "standard", []Option{{Agent: "claude", Ready: true}}, "codex has no ready row"},
		{"unready only", "standard", []Option{{Agent: "codex"}}, "codex has no ready row"},
		{"no served model", "standard", []Option{{Agent: "codex", Provider: "openai", Profile: "chatgpt", Ready: true, Models: []string{}}}, "no ready codex row serves tier standard; nearest: none"},
		{"local is not an implicit tier fallback", "standard", []Option{{Agent: "codex", Provider: "magnitude", Profile: "local", Ready: true}}, "no ready codex row serves tier standard; nearest: none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveTier(reg, table, tc.rows, TierQuery{Agent: "codex", Tier: tc.tier}, time.Now())
			if !errors.Is(err, ErrModelRoute) || err.Error() != ErrModelRoute.Error()+": "+tc.want || got.Model != "" {
				t.Fatalf("ResolveTier = %+v, %v; want ErrModelRoute: %s", got, err, tc.want)
			}
		})
	}
}

func TestResolveTierServedRefusal(t *testing.T) {
	vaulttest.Use(t)
	reg := routeRegistry(t)
	reg.Routing.ModelRoutes = map[string][]string{"sonnet": {"databricks:dev", "databricks:qa", "openai:openai"}}
	now := time.Now()
	for _, profile := range []string{"dev", "qa"} {
		if err := served.Save(served.Served{Profile: profile, FetchedAt: now, Models: []served.ServedModel{
			{ID: "fixture-z"}, {ID: "fixture-a"},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	table := &router.RouteTable{Rows: map[string]map[string]router.Cell{"codex": {"sonnet": {Model: "gpt-6.1-sol", Effort: "low"}}}}
	for _, tc := range []struct {
		name     string
		fallback bool
	}{
		{"unserved rows yield to next route", true},
		{"nearest ids sorted and deduplicated", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := []Option{
				{Agent: "codex", Provider: "databricks", Profile: "dev", Ready: true},
				{Agent: "codex", Provider: "databricks", Profile: "qa", Ready: true},
				{Agent: "codex", Provider: "openai", Profile: "openai", Ready: tc.fallback},
			}
			got, err := ResolveTier(reg, table, rows, TierQuery{Agent: "codex", Tier: "standard"}, now)
			if tc.fallback {
				want := Resolution{Option: rows[2], Alias: "sonnet", Model: "gpt-6.1-sol", Effort: "low"}
				if err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("ResolveTier = %+v, %v; want openai/gpt-6.1-sol/low without step", got, err)
				}
				return
			}
			want := ErrModelRoute.Error() + ": no ready codex row serves tier standard; nearest: fixture-a, fixture-z"
			if !errors.Is(err, ErrModelRoute) || err.Error() != want || got.Model != "" {
				t.Fatalf("ResolveTier = %+v, %v; want %q", got, err, want)
			}
		})
	}
}
