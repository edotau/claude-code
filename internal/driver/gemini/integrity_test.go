package gemini

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

func TestDriverMetadataArgvAndStdin(t *testing.T) {
	d := New("/bin/agy")
	if d.Agent() != route.AgentGemini || !slices.Equal(d.Runners(), []route.Runner{route.RunnerCLI}) || d.Abilities() != nil {
		t.Fatalf("metadata = (%q, %v, %v), want gemini/[cli]/nil", d.Agent(), d.Runners(), d.Abilities())
	}
	spec := subagents.LaunchSpec{
		Prompt: "explain", SystemPrompt: "be brief", SessionID: "conv-1", Tools: true,
		OutputSchema: []byte(`{"type":"object"}`),
		Route:        route.Resolved{Model: "fixture-gemini"},
	}
	argv := Argv(spec)
	for _, want := range []string{"--input-format", "stream-json", "--model", "fixture-gemini", "--conversation", "conv-1", "--json-schema", "--dangerously-skip-permissions", "-p="} {
		if !slices.Contains(argv, want) {
			t.Fatalf("Argv missing %q: %v", want, argv)
		}
	}
	noToolsSpec := subagents.LaunchSpec{Prompt: "answer", SystemPrompt: "sys", Tools: false}
	if slices.Contains(Argv(noToolsSpec), "--dangerously-skip-permissions") {
		t.Fatalf("tools=false Argv must omit skip-permissions: %v", Argv(noToolsSpec))
	}
	raw, err := stdinLine(noToolsSpec)
	if err != nil {
		t.Fatalf("stdinLine: %v", err)
	}
	var payload struct {
		Event   string            `json:"event"`
		Message map[string]string `json:"message"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.Event != "user" {
		t.Fatalf("stdinLine decoded = (%+v, %v), want user event JSON", payload, err)
	}
	if !strings.Contains(payload.Message["content"], "sys\n\nanswer") || !strings.HasPrefix(payload.Message["content"], toolLessPreamble) {
		t.Fatalf("stdin content = %q, want toolLessPreamble and system+prompt", payload.Message["content"])
	}
}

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
		{"unexpected failure", true, status.ErrTransient},
		{"unexpected failure", false, status.ErrFatal},
	}
	for _, tc := range cases {
		if got := Classify(tc.text, tc.retryable); got != tc.want {
			t.Errorf("Classify(%q, %v) = %q, want %q", tc.text, tc.retryable, got, tc.want)
		}
	}
}
