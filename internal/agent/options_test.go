package agent

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/router"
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
