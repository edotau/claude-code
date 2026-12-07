package exec

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
)

func TestWirePathPerWire(t *testing.T) {
	h := NewHTTP(route.AgentClaude, "http://127.0.0.1:18765/")
	cases := []struct {
		wire  route.Wire
		model route.ModelID
		want  string
	}{
		{route.WireAnthropic, "claude-sonnet-4-6", "/v1/messages"},
		{route.WireOpenAI, "gpt-5", "/v1/chat/completions"},
		{route.WireResponses, "gpt-5", "/v1/responses"},
		{route.WireGemini, "gemini-2.5-pro", "/v1beta/models/gemini-2.5-pro:streamGenerateContent"},
		{route.WireGemini, "tuned/gemini-2.5-pro", "/v1beta/models/tuned%2Fgemini-2.5-pro:streamGenerateContent"},
	}
	for _, tc := range cases {
		t.Run(string(tc.wire)+"/"+string(tc.model), func(t *testing.T) {
			spec := subagents.LaunchSpec{
				Trace: subagents.Trace{Dispatch: dispatchID},
				Route: route.Resolved{Wire: tc.wire, Model: tc.model, Profile: "work"},
			}
			path, ok := wirePath(spec)
			if !ok || path != tc.want {
				t.Fatalf("wirePath = %q, %v; want %q", path, ok, tc.want)
			}
			want := "http://127.0.0.1:18765/p/work/d/" + string(dispatchID) + tc.want
			if got := h.url(spec, path); got != want {
				t.Fatalf("url = %q, want %q", got, want)
			}
		})
	}
	if path, ok := wirePath(subagents.LaunchSpec{Route: route.Resolved{Wire: route.WireInvocations}}); ok || path != "" {
		t.Fatalf("an unserved wire must report false, got %q", path)
	}
}
