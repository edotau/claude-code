package models

import (
	"errors"
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
)

func TestUnservedRanking(t *testing.T) {
	err := Unserved("gpt-5o", []route.ModelID{"claude-opus", "gpt-5", "gpt-4o", "gpt-5", "gpt-4"})
	if !errors.Is(err, ErrUnserved) {
		t.Fatalf("Unserved() does not unwrap to ErrUnserved: %v", err)
	}
	want := []route.ModelID{"gpt-4o", "gpt-5", "gpt-4"}
	if !slices.Equal(err.Nearest, want) {
		t.Fatalf("Nearest = %v; want %v", err.Nearest, want)
	}
	empty := Unserved("gpt-5", nil)
	if !errors.Is(empty, ErrUnserved) || len(empty.Nearest) != 0 {
		t.Fatalf("Unserved(empty) = %+v; want empty nearest", empty)
	}
}

func TestCLIAliasStrictDecodeAndScope(t *testing.T) {
	baseModels := `"models":[
		{"id":"claude-opus-5-5","family":"claude","tier":"deep","wire":"anthropic"},
		{"id":"claude-sonnet-5-5","family":"claude","tier":"standard","wire":"anthropic"}
	]`
	valid := `{"schema":1,` + baseModels + `,"cli_aliases":[
		{"name":"opusplan","agent":"claude","model":"claude-opus-5-5","also":["claude-sonnet-5-5"],"pass":true}
	]}`
	cat, err := LoadJSON([]byte(valid))
	if err != nil {
		t.Fatalf("LoadJSON(valid cli_aliases) = %v", err)
	}
	row, ok := cat.CLIAlias(route.AgentClaude, "opusplan")
	if !ok || row.Model != "claude-opus-5-5" || !row.Pass || !slices.Equal(row.Also, []route.ModelID{"claude-sonnet-5-5"}) {
		t.Fatalf("CLIAlias(claude, opusplan) = (%+v, %v)", row, ok)
	}
	if _, leaked := cat.CLIAlias(route.AgentCodex, "opusplan"); leaked {
		t.Fatal("CLIAlias leaked claude alias to codex")
	}
	badAliases := []struct{ name, snippet string }{
		{"missing name", `[{"agent":"claude","model":"claude-opus-5-5","also":[],"pass":false}]`},
		{"missing agent", `[{"name":"best","model":"claude-opus-5-5","also":[],"pass":false}]`},
		{"missing model", `[{"name":"best","agent":"claude","also":[],"pass":false}]`},
		{"missing also", `[{"name":"best","agent":"claude","model":"claude-opus-5-5","pass":false}]`},
		{"missing pass", `[{"name":"best","agent":"claude","model":"claude-opus-5-5","also":[]}]`},
		{"null also", `[{"name":"best","agent":"claude","model":"claude-opus-5-5","also":null,"pass":false}]`},
		{"unknown key", `[{"name":"best","agent":"claude","model":"claude-opus-5-5","also":[],"pass":false,"extra":1}]`},
		{"unknown model", `[{"name":"best","agent":"claude","model":"claude-nope","also":[],"pass":false}]`},
		{"unknown also", `[{"name":"best","agent":"claude","model":"claude-opus-5-5","also":["claude-nope"],"pass":false}]`},
		{"shadows id", `[{"name":"claude-opus-5-5","agent":"claude","model":"claude-opus-5-5","also":[],"pass":false}]`},
		{"shadows alias", `[{"name":"opus","agent":"claude","model":"claude-opus-5-5","also":[],"pass":false}]`},
		{"duplicate", `[{"name":"best","agent":"claude","model":"claude-opus-5-5","also":[],"pass":false},{"name":"best","agent":"claude","model":"claude-sonnet-5-5","also":[],"pass":false}]`},
		{"also repeats model", `[{"name":"best","agent":"claude","model":"claude-opus-5-5","also":["claude-opus-5-5"],"pass":false}]`},
	}
	for _, tc := range badAliases {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"schema":1,` + baseModels + `,"cli_aliases":` + tc.snippet + `}`
			if _, err := LoadJSON([]byte(raw)); err == nil {
				t.Fatalf("LoadJSON(%s) = nil, want error", tc.name)
			}
		})
	}
}
