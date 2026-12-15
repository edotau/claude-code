package main

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/event"
)

func TestEmptyForDialect(t *testing.T) {
	cases := []struct {
		agent, ev, want string
	}{
		{"", string(event.PreToolUse), emptyReply},
		{"claude", string(event.PostToolUse), emptyReply},
		{"gemini", string(event.PreToolUse), ""},
		{"gemini", string(event.PostToolUse), emptyReply},
		{"copilot", string(event.PreToolUse), ""},
		{"copilot", string(event.PostToolUse), ""},
	}
	for _, tc := range cases {
		if got := string(emptyFor(tc.agent, tc.ev)); got != tc.want {
			t.Errorf("emptyFor(%q, %q) = %q, want %q", tc.agent, tc.ev, got, tc.want)
		}
	}
}

func TestRunEventsAndLegacyFlags(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CLAUDE_CODE_HOOK_AGENT", "")

	var out, errBuf bytes.Buffer
	run([]string{"--events"}, strings.NewReader(""), &out, &errBuf)
	if errBuf.Len() != 0 {
		t.Fatalf("--events stderr = %q, want empty", errBuf.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) == 0 || lines[0] == "" {
		t.Fatal("--events printed no events")
	}
	prevIdx := -1
	for _, line := range lines {
		idx := slices.Index(event.HookEvent("").Known(), event.HookEvent(line))
		if idx <= prevIdx {
			t.Fatalf("event %q out of canonical order or unknown (idx=%d prev=%d)", line, idx, prevIdx)
		}
		prevIdx = idx
	}

	out.Reset()
	run([]string{string(event.PreToolUse), "--safety-scan"}, strings.NewReader(""), &out, &errBuf)
	if out.String() != emptyReply {
		t.Errorf("--safety-scan stdout = %q, want %q", out.String(), emptyReply)
	}
	t.Setenv("CLAUDE_CODE_HOOK_AGENT", "gemini")
	out.Reset()
	run([]string{string(event.PreToolUse), "--async"}, strings.NewReader(""), &out, &errBuf)
	if out.Len() != 0 {
		t.Errorf("gemini --async PreToolUse stdout = %q, want empty", out.String())
	}
	// Zero-argument invocation must not panic.
	t.Setenv("CLAUDE_CODE_HOOK_AGENT", "")
	out.Reset()
	errBuf.Reset()
	run(nil, strings.NewReader("{}"), &out, &errBuf)
	if strings.Contains(errBuf.String(), "panic:") {
		t.Fatalf("zero-arg run panicked: %q", errBuf.String())
	}
}
