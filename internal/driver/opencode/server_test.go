package opencode

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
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
