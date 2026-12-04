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
