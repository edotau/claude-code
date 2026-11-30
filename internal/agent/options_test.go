package agent

import (
	"encoding/json"
	"strings"
	"testing"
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
}
