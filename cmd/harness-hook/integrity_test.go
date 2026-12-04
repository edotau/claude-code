package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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
	t.Setenv("HARNESS_HOOK_AGENT", "")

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
		idx := slices.Index(canonicalEvents, event.HookEvent(line))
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
	t.Setenv("HARNESS_HOOK_AGENT", "gemini")
	out.Reset()
	run([]string{string(event.PreToolUse), "--async"}, strings.NewReader(""), &out, &errBuf)
	if out.Len() != 0 {
		t.Errorf("gemini --async PreToolUse stdout = %q, want empty", out.String())
	}
}

func TestTelemetryPathAndFailOpenRun(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("HARNESS_HOOK_AGENT", "")

	est := time.FixedZone("EST", -5*3600)
	ts := time.Date(2026, 12, 4, 22, 0, 0, 0, est)
	wantPath := filepath.Join(dir, "telemetry", "telemetry-20261205.jsonl")
	if got := telemetryPath(dir, ts); got != wantPath {
		t.Errorf("telemetryPath() = %q, want %q", got, wantPath)
	}

	var out, errBuf bytes.Buffer
	run([]string{string(event.Notification)}, strings.NewReader("{bad json"), &out, &errBuf)
	if errBuf.Len() == 0 {
		t.Error("malformed JSON produced no stderr warning")
	}
	if !json.Valid(out.Bytes()) {
		t.Errorf("fail-open stdout is not valid JSON: %q", out.String())
	}
}
