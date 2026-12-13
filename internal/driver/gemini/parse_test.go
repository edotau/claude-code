package gemini

import (
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
)

func TestParserStreamAndOutcome(t *testing.T) {
	p := NewParser()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	p.Stdout([]byte(`{"event":"init","conversation_id":"c-99"}`), now)
	p.Stdout([]byte(`{"event":"step_update","step_update":{"step_type":"tool","tool_name":"read","state":"RUNNING"}}`), now)
	p.Stdout([]byte(`{"event":"step_update","step_update":{"step_type":"tool","tool_name":"read","state":"DONE"}}`), now)
	p.Stdout([]byte(`{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"done"}}`), now)
	p.Stdout([]byte(`{"event":"result","result":{"status":"SUCCESS","response":"final answer","usage":{"input_tokens":80,"output_tokens":15,"thinking_tokens":5,"cache_read_tokens":10}}}`), now)

	if p.SessionID() != "c-99" {
		t.Fatalf("SessionID = %q, want c-99", p.SessionID())
	}
	out := p.Outcome(0)
	if out.Status != status.DispatchOK || out.Answer != "final answer" {
		t.Fatalf("Outcome(0) = %+v, want OK with final answer", out)
	}
	if out.Usage.InputTokens != 80 || out.Usage.OutputTokens != 20 || out.Usage.ReasoningTokens != 5 {
		t.Fatalf("Usage = %+v, want input=80 output=20(15+5) reasoning=5", out.Usage)
	}

	fail := NewParser()
	fail.Stdout([]byte("plain non-json output"), now)
	fail.Stderr([]byte(`AGY_ERROR: {"short_error":"token expired","status":"UNAUTHENTICATED","retryable":false}`), now)
	fOut := fail.Outcome(1)
	if fOut.Status != status.DispatchFailed || fOut.ErrorKind != status.ErrAuth || !strings.Contains(fOut.PartialOutput, "plain non-json") {
		t.Fatalf("failed Outcome(1) = %+v, want ErrAuth with preserved non-JSON partial output", fOut)
	}
}

func TestClassifyErrors(t *testing.T) {
	cases := []struct {
		text      string
		retryable bool
		want      status.ErrorKind
	}{
		{"HTTP 401 unauthorized", false, status.ErrAuth},
		{"RESOURCE_EXHAUSTED: quota exceeded", false, status.ErrQuota},
		{"code 429 too many requests", true, status.ErrRateLimit},
		{"HTTP 503 service unavailable", false, status.ErrTransient},
		{"DEADLINE_EXCEEDED waiting for reply", false, status.ErrTimeout},
		{"HTTP 400 maximum context length exceeded", false, status.ErrContext},
		{"HTTP 400 malformed request body", false, status.ErrUsage},
		{`invalid model selection (--model "gemini-3-8-flash" --effort "high"): --effort is not supported for model "gemini-3-8-flash"`, false, status.ErrUsage},
		{"unexpected failure", true, status.ErrTransient},
		{"unexpected failure", false, status.ErrFatal},
	}
	for _, tc := range cases {
		if got := Classify(tc.text, tc.retryable); got != tc.want {
			t.Errorf("Classify(%q, %v) = %q, want %q", tc.text, tc.retryable, got, tc.want)
		}
	}
}

func TestParserDedupesErrorsAndCapturesTrajectoryStack(t *testing.T) {
	now := time.Date(2026, 12, 13, 13, 10, 0, 0, time.UTC)

	p := NewParser()
	msg := `invalid model selection (--model "gemini-3-8-flash" --effort "high"): --effort is not supported for model "gemini-3-8-flash"`
	m1 := p.Stderr([]byte("error: "+msg), now)
	m2 := p.Stdout([]byte(`{"event":"result","result":{"status":"ERROR","error":"invalid model selection (--model \"gemini-3-8-flash\" --effort \"high\"): --effort is not supported for model \"gemini-3-8-flash\""}}`), now)
	errCount := 0
	for _, m := range append(m1, m2...) {
		if m.Kind == "error" {
			errCount++
		}
	}
	if errCount != 1 {
		t.Fatalf("StreamError count = %d, want 1 (deduped)", errCount)
	}
	if out := p.Outcome(1); out.ErrorKind != status.ErrUsage {
		t.Fatalf("Outcome(1).ErrorKind = %q, want %q", out.ErrorKind, status.ErrUsage)
	}

	stack := NewParser()
	for _, line := range []string{
		"Trajectory ID: dcd03e0c-909f-4a18-b7e8-643240be5e6e",
		"Error: agent executor error: generating and executing: A response attempt was blocked by content safety filters",
		"(1) attached stack trace",
		"  -- stack trace:",
		"  | google3/third_party/oneharness/internal/agentexecutor/agentexecutor.(*AgentExecutor).execute",
		"Wraps: (2) agent executor error",
		"Error types: (1) *withstack.withStack (2) *errutil.withPrefix",
	} {
		stack.Stderr([]byte(line), now)
	}
	sOut := stack.Outcome(1)
	if !strings.Contains(sOut.Error, "dcd03e0c-909f-4a18-b7e8-643240be5e6e") ||
		!strings.Contains(sOut.Error, "blocked by content safety filters") ||
		strings.Contains(sOut.Error, "Error types:") {
		t.Fatalf("stack Outcome(1).Error = %q, want trajectory id and safety filter message", sOut.Error)
	}
}
