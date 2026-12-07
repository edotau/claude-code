package codex

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

func TestDriverMetadataAndArguments(t *testing.T) {
	d := New("/bin/codex", "approval_policy=never")
	if d.Agent() != route.AgentCodex || !slices.Equal(d.Runners(), []route.Runner{route.RunnerCLI}) {
		t.Fatalf("metadata = (%q, %v), want codex/[cli]", d.Agent(), d.Runners())
	}
	if len(d.Abilities()) == 0 || d.Abilities()[0].Ability != subagents.AbilityFanOut {
		t.Fatalf("Abilities = %+v, want fan_out row", d.Abilities())
	}
	spec := subagents.LaunchSpec{
		Workdir: "/tmp/work", Prompt: "hello", SystemPrompt: "sys", SessionID: "thr-1",
		Attach: []string{"img.png"}, Tools: false,
		Route: route.Resolved{Model: "fixture-codex", Effort: route.EffortHigh},
	}
	args, stdin := d.arguments(spec)
	if stdin != nil {
		t.Fatal("small prompt should stay on argv, got non-nil stdin")
	}
	for _, want := range []string{"exec", "--json", "-C", "/tmp/work", "-m", "fixture-codex", "--sandbox", "read-only", "resume", "--image", "img.png", "thr-1"} {
		if !slices.Contains(args, want) {
			t.Fatalf("arguments missing %q: %v", want, args)
		}
	}
	// Prompts past 100 KiB move to stdin so exec never hits E2BIG.
	bigSpec := subagents.LaunchSpec{Prompt: strings.Repeat("a", 101*1024), Tools: true}
	bigArgs, bigStdin := d.arguments(bigSpec)
	if bigStdin == nil || bigArgs[len(bigArgs)-1] != "-" {
		t.Fatalf("large prompt args = %v, stdin = %v; want trailing '-' and stdin reader", bigArgs, bigStdin)
	}
	if got, _ := io.ReadAll(bigStdin); len(got) != len(bigSpec.Prompt) {
		t.Fatalf("stdin len = %d, want %d", len(got), len(bigSpec.Prompt))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := d.Start(ctx, spec); !errors.Is(err, context.Canceled) {
		t.Fatalf("Start with canceled ctx = %v, want context.Canceled", err)
	}
}

func TestStreamConsumeAndCompletion(t *testing.T) {
	h := newSession(nil, subagents.LaunchSpec{})
	lines := []string{
		`{"type":"thread.started","thread_id":"thr-42"}`,
		`{"type":"item.updated","item":{"id":"m1","type":"agent_message","text":"hel"}}`,
		`{"type":"item.completed","item":{"id":"m1","type":"agent_message","text":"hello"}}`,
		`{"type":"item.completed","item":{"id":"t1","type":"command_execution","aggregated_output":"ok"}}`,
		`{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":40,"cache_write_input_tokens":10,"output_tokens":20}}`,
	}
	for _, line := range lines {
		if err := h.consume([]byte(line)); err != nil {
			t.Fatalf("consume(%s): %v", line, err)
		}
	}
	comp := h.completion(nil)
	if comp.Status != status.DispatchOK || comp.Answer != "hello" || comp.SessionID != "thr-42" {
		t.Fatalf("completion = %+v, want OK/hello/thr-42", comp)
	}
	if comp.Usage.InputTokens != 50 || comp.Usage.CacheReadTokens != 40 || comp.Usage.OutputTokens != 20 {
		t.Fatalf("usage = %+v, want net input=50 cache_read=40 output=20", comp.Usage)
	}

	failSess := newSession(nil, subagents.LaunchSpec{})
	if err := failSess.consume([]byte(`{"type":"turn.failed","error":{"message":"rate limit"}}`)); err != nil {
		t.Fatalf("consume turn.failed: %v", err)
	}
	failed := failSess.completion(nil)
	if failed.Status != status.DispatchFailed || !strings.Contains(failed.Error, "rate limit") {
		t.Fatalf("failed completion = %+v, want DispatchFailed with error text", failed)
	}
	if err := failSess.consume([]byte("{broken")); err == nil {
		t.Fatal("consume malformed JSON succeeded, want error")
	}
}

func TestRoutedEndpointOverridesAndNormalization(t *testing.T) {
	cases := []struct {
		endpoint, wantBase string
	}{
		{"http://127.0.0.1:18765/p/prod/v1", "http://127.0.0.1:18765/p/prod/v1"},
		{"http://127.0.0.1:18765/p/prod/v1/", "http://127.0.0.1:18765/p/prod/v1"},
		{"http://127.0.0.1:18765/p/prod/responses", "http://127.0.0.1:18765/p/prod"},
		{"http://127.0.0.1:18765/p/prod/v1/responses/", "http://127.0.0.1:18765/p/prod/v1"},
		{"http://127.0.0.1:18765/p/prod/responses/responses", "http://127.0.0.1:18765/p/prod"},
	}
	d := New("/bin/codex", "approval_policy=never")
	for _, tc := range cases {
		spec := subagents.LaunchSpec{
			Prompt: "hi",
			Route: route.Resolved{
				Agent: route.AgentCodex, Provider: route.ProviderDatabricks, Profile: "prod",
				Model: "gpt-6-astra", Wire: route.WireResponses, Endpoint: tc.endpoint, ViaProxy: true,
			},
		}
		args, _ := d.arguments(spec)
		for _, want := range []string{
			`model_provider="claude-code"`, `model_providers.claude-code.name="claude-code"`,
			`model_providers.claude-code.base_url="` + tc.wantBase + `"`,
			`model_providers.claude-code.wire_api="responses"`, `model_providers.claude-code.env_key="OPENAI_API_KEY"`,
		} {
			if !slices.Contains(args, want) {
				t.Fatalf("endpoint %q missing %s: %v", tc.endpoint, want, args)
			}
		}
		if strings.Contains(tc.wantBase+"/responses", "/responses/responses") {
			t.Fatalf("normalized base_url %q still doubles /responses", tc.wantBase)
		}
		if slices.Index(args, "approval_policy=never") <= slices.Index(args, `model_provider="claude-code"`) {
			t.Fatalf("driver config should follow endpointSettings: %v", args)
		}
	}
	// Own-login launches with an empty endpoint must not inject a model_provider override.
	if ownArgs, _ := d.arguments(subagents.LaunchSpec{Prompt: "hi"}); slices.Contains(ownArgs, `model_provider="claude-code"`) {
		t.Fatalf("empty endpoint unexpectedly injected model_provider: %v", ownArgs)
	}
}
