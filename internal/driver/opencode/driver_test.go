package opencode

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// An unmappable provider fails the start with a usage error rather than silently dropping the model.
func TestModelRefUnmappableFailsExplicitly(t *testing.T) {
	for name, provider := range map[string]func(route.Resolved) string{
		"empty provider id":   func(route.Resolved) string { return "" },
		"slashed provider id": func(route.Resolved) string { return "dbx/gateway" },
	} {
		t.Run(name, func(t *testing.T) {
			r := route.Resolved{Provider: route.ProviderDatabricks, Model: "meta/llama-4-maverick"}
			got, err := (&Driver{provider: provider}).modelRef(r)
			if got != nil || err == nil {
				t.Fatalf("modelRef = %+v, %v; want an error", got, err)
			}
			var se startError
			if !errors.As(err, &se) || se.Kind() != status.ErrUsage {
				t.Fatalf("error %v should be a usage startError", err)
			}
			if msg := err.Error(); !strings.Contains(msg, `"meta/llama-4-maverick"`) || !strings.Contains(msg, `"databricks"`) {
				t.Fatalf("error %q should name the model and provider", msg)
			}
		})
	}
}

func TestAbilitiesCodeModeFlagAndServerIsolation(t *testing.T) {
	d := New("/bin/opencode", Options{})
	var found bool
	for _, row := range d.Abilities() {
		if row.Ability == subagents.AbilityCodeMode {
			found = true
			if !row.Verified || row.Switch.Name != "OPENCODE_FLAGS" || row.Switch.Value != "full_codemode" {
				t.Fatalf("code_mode row = %+v, want verified OPENCODE_FLAGS=full_codemode", row)
			}
		}
	}
	if !found {
		t.Fatal("Abilities missing code_mode")
	}
	base := []string{"HOME=/tmp", "USER=dev"}
	cm := withAbilityEnv(base, []subagents.AbilityPlan{{
		Ability: subagents.AbilityCodeMode, Applied: true,
		Switch: &subagents.Switch{Kind: subagents.SwitchEnv, Name: "OPENCODE_FLAGS", Value: "full_codemode"},
	}})
	if !slices.Contains(cm, "OPENCODE_FLAGS=full_codemode") {
		t.Fatalf("withAbilityEnv missing OPENCODE_FLAGS: %v", cm)
	}
	if AffinityKey("/bin/opencode", base) == AffinityKey("/bin/opencode", cm) {
		t.Fatal("AffinityKey must differ when OPENCODE_FLAGS=full_codemode is set so codemode isolates its server")
	}
}

func TestToolRulesLastMatchWinsOrdering(t *testing.T) {
	cases := []struct {
		name string
		spec subagents.LaunchSpec
		want []permissionRule
	}{
		{
			name: "tools disabled denies all",
			spec: subagents.LaunchSpec{Tools: false},
			want: []permissionRule{{Action: "*", Resource: "*", Effect: "deny"}},
		},
		{
			name: "Explore read-only allows all then denies edit",
			spec: subagents.LaunchSpec{Tools: true, ReadOnly: true, DisallowedTools: []string{"Agent"}},
			want: []permissionRule{
				{Action: "*", Resource: "*", Effect: "allow"},
				{Action: "edit", Resource: "*", Effect: "deny"},
				{Action: "task", Resource: "*", Effect: "deny"},
			},
		},
		{
			name: "AllowedTools starts with deny-all then allows listed tools and overrides edit to deny when ReadOnly",
			spec: subagents.LaunchSpec{Tools: true, ReadOnly: true, AllowedTools: []string{"Read", "Grep", "Edit"}},
			want: []permissionRule{
				{Action: "*", Resource: "*", Effect: "deny"},
				{Action: "read", Resource: "*", Effect: "allow"},
				{Action: "edit", Resource: "*", Effect: "deny"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := toolRules(tc.spec)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("toolRules() = %+v, want %+v", got, tc.want)
			}
		})
	}
}
