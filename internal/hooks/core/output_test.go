package core

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/hosttest"
)

type failingOutputWriter struct {
	partial bool
}

func (w failingOutputWriter) Write(p []byte) (int, error) {
	if w.partial {
		return len(p) / 2, io.ErrClosedPipe
	}
	return 0, io.ErrClosedPipe
}

func TestEmitStdoutFailureBlocks(t *testing.T) {
	cases := []struct {
		name, agent, event string
		result             Result
	}{
		{"claude-denial", AgentClaude, "PreToolUse", Result{Decision: Block, Reason: "denied"}},
		{"codex-denial", AgentCodex, "PreToolUse", Result{Decision: Block, Reason: "denied"}},
		{"copilot-denial", AgentCopilot, "PreToolUse", Result{Decision: Block, Reason: "denied"}},
		{"claude-worktree", AgentClaude, "WorktreeCreate", Result{Stdout: "/worktrees/task"}},
		{"codex-worktree", AgentCodex, "WorktreeCreate", Result{Stdout: "/worktrees/task"}},
	}
	for _, tc := range cases {
		for _, mode := range []struct {
			name    string
			partial bool
		}{{"rejected", false}, {"partial", true}} {
			t.Run(tc.name+"/"+mode.name, func(t *testing.T) {
				var stderr bytes.Buffer
				code := Emit(tc.agent, tc.event, tc.result, failingOutputWriter{partial: mode.partial}, &stderr)
				want := ExitProceed
				if tc.event == "PreToolUse" {
					want = ExitBlock
				}
				if code != want {
					t.Errorf("Emit exit = %d, want %d after stdout failure", code, want)
				}
				if want := "hook: write output: " + io.ErrClosedPipe.Error() + "\n"; stderr.String() != want {
					t.Errorf("stderr = %q, want %q", stderr.String(), want)
				}
			})
		}
	}
}

// Ruling 4: Codex has no ask decision — ask must render as deny. oneDoc also proves a single JSON document.
func TestOutputCodexAskMapsToDeny(t *testing.T) {
	m := hosttest.OneDoc(t, outputCodex("PreToolUse", Result{Decision: Ask, Reason: "needs review"}))
	h, _ := m["hookSpecificOutput"].(map[string]any)
	if h["permissionDecision"] != "deny" || h["permissionDecisionReason"] != "needs review" {
		t.Errorf("ask must map to deny: %v", m)
	}
}

// The wire shape codex-agent-route emits today: an updatedInput on PreToolUse is an explicit allow.
func TestOutputCodexAllowCarriesUpdatedInput(t *testing.T) {
	m := hosttest.OneDoc(t, outputCodex("PreToolUse", Result{UpdatedInput: map[string]any{"model": "m", "reasoning_effort": "high"}}))
	h, _ := m["hookSpecificOutput"].(map[string]any)
	if h["permissionDecision"] != "allow" {
		t.Errorf("updatedInput on PreToolUse must be an explicit allow: %v", m)
	}
	got, _ := h["updatedInput"].(map[string]any)
	if got["model"] != "m" || got["reasoning_effort"] != "high" {
		t.Errorf("updatedInput = %v", got)
	}
}

func TestOutputCodexBlockDeniesWithReason(t *testing.T) {
	m := hosttest.OneDoc(t, outputCodex("PreToolUse", Result{Decision: Block, Reason: "no"}))
	h, _ := m["hookSpecificOutput"].(map[string]any)
	if h["permissionDecision"] != "deny" || h["permissionDecisionReason"] != "no" {
		t.Errorf("block must deny with reason: %v", m)
	}
}

// updatedInput is a PreToolUse-only concept: outside that event it must not leak a permissionDecision.
func TestOutputCodexUpdatedInputIgnoredOutsidePreToolUse(t *testing.T) {
	if out := outputCodex("PostToolUse", Result{UpdatedInput: map[string]any{"model": "m"}}); out != "" {
		t.Errorf("non-PreToolUse updatedInput must render nothing, got %q", out)
	}
	m := hosttest.OneDoc(t, outputCodex("PostToolUse", Result{UpdatedInput: map[string]any{"model": "m"}, Context: "c"}))
	h, _ := m["hookSpecificOutput"].(map[string]any)
	if _, ok := h["permissionDecision"]; ok {
		t.Errorf("permissionDecision outside PreToolUse: %v", m)
	}
	if _, ok := h["updatedInput"]; ok {
		t.Errorf("updatedInput outside PreToolUse: %v", m)
	}
}

// Codex reads exactly one Claude-schema document even when context and system message are multi-part.
func TestOutputCodexSingleDocument(t *testing.T) {
	m := hosttest.OneDoc(t, outputCodex("PreToolUse", Result{Decision: Ask, Reason: "r", Context: "c1\n\nc2", SystemMessage: "a; b"}))
	h, _ := m["hookSpecificOutput"].(map[string]any)
	if h["additionalContext"] != "c1\n\nc2" || m["systemMessage"] != "a; b" {
		t.Errorf("codex uses the claude-compatible schema in one document: %v", m)
	}
}

func TestOutputClaudeShape(t *testing.T) {
	m := hosttest.OneDoc(t, claudeDoc("PreToolUse", Result{Decision: Block, Reason: "r", Context: "c", SystemMessage: "s"}, claudeStyle{}))
	h, _ := m["hookSpecificOutput"].(map[string]any)
	if h["hookEventName"] != "PreToolUse" || h["permissionDecision"] != "deny" || h["permissionDecisionReason"] != "r" || h["additionalContext"] != "c" || m["systemMessage"] != "s" {
		t.Errorf("shape: %v", m)
	}
	if claudeDoc("PreToolUse", Result{}, claudeStyle{}) != "" {
		t.Error("empty result must print nothing")
	}
}

func TestOutputCopilotAskIsDeny(t *testing.T) {
	m := hosttest.OneDoc(t, outputCopilot("PreToolUse", Result{Decision: Ask, Reason: "r", Context: "c"}))
	if m["permissionDecision"] != "deny" || m["permissionDecisionReason"] != "r" || m["additionalContext"] != "c" {
		t.Errorf("ask must map to deny: %v", m)
	}
}

// memory-start's context reaches the model in codex's and copilot's own SessionStart shapes (probed live).
func TestEmitSessionStartContextShapePerAgent(t *testing.T) {
	var out, errb bytes.Buffer
	if code := Emit(AgentCodex, "SessionStart", Result{Context: "memory"}, &out, &errb); code != 0 {
		t.Fatalf("codex exit %d: %s", code, errb.String())
	}
	inner, _ := hosttest.OneDoc(t, out.String())["hookSpecificOutput"].(map[string]any)
	if inner["hookEventName"] != "SessionStart" || inner["additionalContext"] != "memory" {
		t.Errorf("codex SessionStart = %v, want hookSpecificOutput{hookEventName, additionalContext}", inner)
	}
	out.Reset()
	if code := Emit(AgentCopilot, "SessionStart", Result{Context: "memory"}, &out, &errb); code != 0 {
		t.Fatalf("copilot exit %d: %s", code, errb.String())
	}
	if m := hosttest.OneDoc(t, out.String()); m["additionalContext"] != "memory" || m["hookSpecificOutput"] != nil {
		t.Errorf("copilot SessionStart = %v, want the flat additionalContext", m)
	}
}

func TestDialectOf(t *testing.T) {
	ask := Result{Decision: Ask, Reason: "r", Context: "c", UpdatedInput: map[string]any{"k": "v"}}
	claude := func(event string, r Result) string { return claudeDoc(event, r, claudeStyle{}) }
	cases := []struct {
		agent    string
		build    func(string, Result) string
		jsonDeny bool
	}{
		{AgentClaude, claude, false},
		{AgentCodex, outputCodex, false},
		{AgentCopilot, outputCopilot, false},
		{AgentGemini, outputGemini, true},
		{"no-such-agent", claude, false},
	}
	for _, tc := range cases {
		d := DialectOf(tc.agent)
		if got, want := d.Build("PreToolUse", ask), tc.build("PreToolUse", ask); got != want || want == "" {
			t.Errorf("%s: Build = %q, want %q", tc.agent, got, want)
		}
		if d.JSONDeny != tc.jsonDeny {
			t.Errorf("%s: JSONDeny = %v, want %v", tc.agent, d.JSONDeny, tc.jsonDeny)
		}
	}
}

func TestOutputEmitBlockOutsidePreToolUse(t *testing.T) {
	var out, errw bytes.Buffer
	code := Emit(AgentClaude, "Stop", Result{Decision: Block, Reason: "keep going"}, &out, &errw)
	if code != ExitBlock || !strings.Contains(errw.String(), "keep going") || out.Len() != 0 {
		t.Errorf("code=%d stderr=%q stdout=%q", code, errw.String(), out.String())
	}
	out.Reset()
	errw.Reset()
	if code := Emit(AgentClaude, "PreToolUse", Result{Decision: Block, Reason: "r"}, &out, &errw); code != ExitProceed || !strings.Contains(out.String(), "deny") {
		t.Errorf("PreToolUse block rides JSON: code=%d out=%q", code, out.String())
	}
}

// agy's output per event: deny for a block or an ask, {} after a tool, injected steps at start, continue at Stop.
func TestOutputGeminiPerEvent(t *testing.T) {
	cases := []struct {
		name, event string
		r           Result
		want        string
	}{
		{"block denies", "PreToolUse", Result{Decision: Block, Reason: "no"}, `{"decision":"deny","reason":"no"}`},
		{"ask becomes deny", "PreToolUse", Result{Decision: Ask, Reason: "sure?"}, `{"decision":"deny","reason":"sure?"}`},
		{"allow is silent", "PreToolUse", Result{Context: "c"}, ""},
		{"post tool", "PostToolUse", Result{Context: "c"}, "{}"},
		{"start context", "SessionStart", Result{Context: "focus"}, `{"injectSteps":[{"systemMessage":{"systemMessage":"focus"}}]}`},
		{"start empty", "SessionStart", Result{}, ""},
		{"stop block continues", "Stop", Result{Decision: Block, Reason: "again"}, `{"decision":"continue","reason":"again"}`},
		{"stop allows", "Stop", Result{Context: "c"}, ""},
	}
	for _, tc := range cases {
		if got := outputGemini(tc.event, tc.r); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A Stop block reaches agy as the continue document with exit 0; Claude keeps exit 2 with the reason on stderr.
func TestEmitGeminiStopBlockIsJSON(t *testing.T) {
	var out, errw bytes.Buffer
	if code := Emit(AgentGemini, "Stop", Result{Decision: Block, Reason: "keep going"}, &out, &errw); code != ExitProceed ||
		!strings.Contains(out.String(), `"decision":"continue"`) || errw.Len() != 0 {
		t.Errorf("code=%d stdout=%q stderr=%q", code, out.String(), errw.String())
	}
}

func BenchmarkEmit(b *testing.B) {
	r := Result{Context: "memory bank loaded", SystemMessage: "note"}
	b.ReportAllocs()
	for b.Loop() {
		Emit("memory-start", "SessionStart", r, io.Discard, io.Discard)
	}
}
