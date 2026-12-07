package launch

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
)

func TestAgentEndpointNormalization(t *testing.T) {
	codexProxy := route.Resolved{Agent: route.AgentCodex, Provider: route.ProviderDatabricks, Profile: "prod", Wire: route.WireResponses, ViaProxy: true}
	cases := []struct {
		in   string
		want string
	}{
		{"http://127.0.0.1:18765/p/prod", "http://127.0.0.1:18765/p/prod/v1"},
		{"http://127.0.0.1:18765/p/prod/v1", "http://127.0.0.1:18765/p/prod/v1"},
		{"http://127.0.0.1:18765/p/prod/responses", "http://127.0.0.1:18765/p/prod/v1"},
		{"http://127.0.0.1:18765/p/prod/v1/responses/", "http://127.0.0.1:18765/p/prod/v1"},
		{"http://127.0.0.1:18765/p/prod/chat/completions", "http://127.0.0.1:18765/p/prod/v1"},
	}
	for _, tc := range cases {
		if got := AgentEndpoint(codexProxy, Access{BaseURL: tc.in}); got != tc.want {
			t.Errorf("AgentEndpoint(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	// A profile named like an API leaf keeps its /p/<profile> tag; only what follows it is stripped.
	leafNamed := codexProxy
	leafNamed.Profile = "responses"
	for in, want := range map[string]string{
		"http://127.0.0.1:18765/p/responses":           "http://127.0.0.1:18765/p/responses/v1",
		"http://127.0.0.1:18765/p/responses/responses": "http://127.0.0.1:18765/p/responses/v1",
	} {
		if got := AgentEndpoint(leafNamed, Access{BaseURL: in}); got != want {
			t.Errorf("AgentEndpoint(%q) on profile responses = %q, want %q", in, got, want)
		}
	}
}
