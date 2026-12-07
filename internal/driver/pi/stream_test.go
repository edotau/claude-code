package pi

import (
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
)

func TestStreamStateAndVerdicts(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	st := newState()
	lines := []string{
		`not json diagnostics`,
		`{"type":"session","id":"sess-7"}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"plan"}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"ok"}}`,
		`{"type":"tool_execution_start","toolCallId":"tc1","toolName":"bash","args":{"cmd":"ls"}}`,
		`{"type":"tool_execution_end","toolCallId":"tc1","toolName":"bash","isError":false}`,
		`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","usage":{"input":40,"output":12,"cacheRead":5}}}`,
		`{"type":"agent_settled","aborted":false}`,
	}
	for _, l := range lines {
		st.handle([]byte(l), now)
	}
	stat, kind, msg := st.verdict()
	if stat != status.DispatchOK || kind != "" || msg != "" || st.text.String() != "ok" {
		t.Fatalf("verdict = (%q, %q, %q) text=%q, want OK/ok", stat, kind, msg, st.text.String())
	}
	if st.usage.InputTokens != 40 || st.usage.OutputTokens != 12 || st.usage.CacheReadTokens != 5 {
		t.Fatalf("usage = %+v, want 40/12/5", st.usage)
	}
	// Rejected prompts and provider error stop reasons must fail with classified error kinds.
	bad := newState()
	bad.handle([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"429 rate limit exceeded"}}`), now)
	bad.handle([]byte(`{"type":"agent_settled","aborted":false}`), now)
	if bStat, bKind, _ := bad.verdict(); bStat != status.DispatchFailed || bKind != status.ErrRateLimit {
		t.Fatalf("error verdict = (%q, %q), want failed/rate_limit", bStat, bKind)
	}
}
