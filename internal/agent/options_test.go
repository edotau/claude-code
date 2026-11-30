package agent

import (
	"encoding/json"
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
	rows[0].Held = []string{"opus"}
	if got := ModelRows(rows, "opus", routes); len(got) != 1 {
		t.Fatalf("held ModelRows = %+v", got)
	}
	if got := ModelRows(rows, "opus", []string{"databricks:auto", "databricks:dev"}); len(got) != 1 {
		t.Fatalf("auto plus concrete ModelRows = %+v", got)
	}
	held := []Option{{Provider: "databricks", Profile: "dev", Ready: true, Models: []string{"databricks-claude-opus-4-8"}, Held: []string{"databricks-claude-opus-4-8"}}}
	if got := ModelRows(held, "opus", []string{"databricks:auto"}); len(got) != 0 {
		t.Fatalf("held listed row = %+v", got)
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
