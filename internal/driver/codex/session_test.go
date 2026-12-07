package codex

import (
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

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
