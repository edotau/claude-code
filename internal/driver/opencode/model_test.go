package opencode

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// A bare Driver literal exercises modelRef without New, whose pool starts a supervisor goroutine.
func TestModelRefMapsRouteModel(t *testing.T) {
	gateway := func(r route.Resolved) string {
		if r.Provider == route.ProviderDatabricks {
			return "dbx-gateway"
		}
		return string(r.Provider)
	}
	cases := []struct {
		name     string
		provider func(route.Resolved) string
		r        route.Resolved
		want     modelRef
	}{
		{"route provider by default", nil,
			route.Resolved{Provider: route.ProviderAnthropic, Model: "claude-sonnet-4-6"},
			modelRef{ProviderID: "anthropic", ID: "claude-sonnet-4-6"}},
		{"resolved provider mapping", gateway,
			route.Resolved{Provider: route.ProviderDatabricks, Model: "claude-sonnet-4-6"},
			modelRef{ProviderID: "dbx-gateway", ID: "claude-sonnet-4-6"}},
		{"namespaced model id kept whole", gateway,
			route.Resolved{Provider: route.ProviderDatabricks, Model: "meta/llama-4-maverick"},
			modelRef{ProviderID: "dbx-gateway", ID: "meta/llama-4-maverick"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := (&Driver{provider: tc.provider}).modelRef(tc.r)
			if err != nil || got == nil || *got != tc.want {
				t.Fatalf("modelRef = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

func TestModelRefWireShape(t *testing.T) {
	ref := modelRef{ProviderID: "dbx-gateway", ID: "meta/llama-4-maverick"}
	data, err := json.Marshal(ref)
	if err != nil || string(data) != `{"providerID":"dbx-gateway","id":"meta/llama-4-maverick"}` {
		t.Fatalf("serve body model = %s, %v", data, err)
	}
	// opencode splits -m at the first slash only, so the namespace survives the cli runner too.
	argv := cliArgv(subagents.LaunchSpec{Prompt: "hi"}, &ref)
	i := slices.Index(argv, "-m")
	if i < 0 || i+1 >= len(argv) || argv[i+1] != "dbx-gateway/meta/llama-4-maverick" {
		t.Fatalf("cli argv = %q, want -m dbx-gateway/meta/llama-4-maverick", argv)
	}
	if argv := cliArgv(subagents.LaunchSpec{Prompt: "hi"}, nil); slices.Contains(argv, "-m") {
		t.Fatalf("no model must leave opencode's default: %q", argv)
	}
}

func TestModelRefNoModelUsesOpencodeDefault(t *testing.T) {
	got, err := (&Driver{}).modelRef(route.Resolved{Provider: route.ProviderAnthropic})
	if got != nil || err != nil {
		t.Fatalf("modelRef without a model = %+v, %v; want nil, nil", got, err)
	}
}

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
