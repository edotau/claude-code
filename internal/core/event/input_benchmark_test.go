package event_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/event"
)

var (
	preToolUsePayload = []byte(`{
		"hook_event_name": "PreToolUse",
		"session_id": "sess-76298d9f-5b8e-4426-aa12",
		"cwd": "/Users/edotau/.claude",
		"transcript_path": "/Users/edotau/.claude/state/transcript.jsonl",
		"permission_mode": "default",
		"tool_name": "Edit",
		"tool_input": {
			"file_path": "/Users/edotau/.claude/internal/core/event/input.go",
			"old_string": "func old() {}",
			"new_string": "func updated() {}"
		}
	}`)

	postToolUseLargePayload = func() []byte {
		bigOut := strings.Repeat("ok  \tgithub.com/edotau/claude-code/internal/core/route\t0.142s\n", 400)
		raw, _ := json.Marshal(map[string]any{
			"hook_event_name": "PostToolUse",
			"session_id":      "sess-76298d9f-5b8e-4426-aa12",
			"cwd":             "/Users/edotau/.claude",
			"tool_name":       "Bash",
			"tool_input":      map[string]any{"command": "rtk go test ./internal/core/..."},
			"tool_response":   bigOut,
		})
		return raw
	}()
)

func BenchmarkHookInputUnmarshalPreToolUse(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		var in event.HookInput
		if err := json.Unmarshal(preToolUsePayload, &in); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkHookInputUnmarshalLargePostToolUse(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		var in event.HookInput
		if err := json.Unmarshal(postToolUseLargePayload, &in); err != nil {
			b.Fatal(err)
		}
	}
}
