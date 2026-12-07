package event_test

import (
	"encoding/json"
	"testing"

	"github.com/edotau/claude-code/internal/core/event"
)

func TestHookInputUnmarshalAliases(t *testing.T) {
	payload := []byte(`{
		"hookEventName": "PreToolUse",
		"conversationId": "conv-1",
		"workspacePaths": ["/repo/a", "/repo/b"],
		"transcriptPath": "/tmp/t.jsonl",
		"toolName": "Bash",
		"toolArgs": "{\"cmd\":\"ls\"}",
		"toolResult": ["ok", 2],
		"agentType": "gemini",
		"extra": true
	}`)
	var in event.HookInput
	if err := json.Unmarshal(payload, &in); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}
	if in.Event != event.PreToolUse || in.SessionID != "conv-1" || in.CWD != "/repo/a" {
		t.Fatalf("decoded core fields = (%q, %q, %q)", in.Event, in.SessionID, in.CWD)
	}
	if in.ToolName != "Bash" || in.ToolInput["cmd"] != "ls" || in.AgentName != "gemini" {
		t.Fatalf("decoded tool/agent fields = (%q, %v, %q)", in.ToolName, in.ToolInput, in.AgentName)
	}
	if string(in.Raw) != string(payload) {
		t.Fatal("Raw did not preserve input bytes")
	}

	nested := []byte(`{"event":"FutureEvent","toolCall":{"name":"Read","args":{"path":"a.go"}}}`)
	var in2 event.HookInput
	if err := json.Unmarshal(nested, &in2); err != nil {
		t.Fatalf("Unmarshal nested toolCall failed: %v", err)
	}
	if in2.Event != "FutureEvent" || in2.Event.IsValid() {
		t.Fatalf("unknown event = %q (valid=%v), want retained and invalid", in2.Event, in2.Event.IsValid())
	}
	if in2.ToolName != "Read" || in2.ToolInput["path"] != "a.go" {
		t.Fatalf("nested toolCall = (%q, %v)", in2.ToolName, in2.ToolInput)
	}
}

func TestHookInputInvalidAndNull(t *testing.T) {
	in := event.HookInput{Event: event.Stop, SessionID: "keep"}
	if err := json.Unmarshal([]byte(`{bad`), &in); err == nil {
		t.Fatal("expected error for malformed JSON")
	}
	if in.Event != event.Stop || in.SessionID != "keep" {
		t.Fatalf("failed Unmarshal mutated receiver: %+v", in)
	}

	if err := json.Unmarshal([]byte(`null`), &in); err != nil {
		t.Fatalf("Unmarshal null failed: %v", err)
	}
	if in.Event != "" || in.SessionID != "" {
		t.Fatalf("Unmarshal null did not clear receiver: %+v", in)
	}

	var badArgs event.HookInput
	if err := json.Unmarshal([]byte(`{"toolArgs":"not-json","cwd":123,"workingDirectory":"/w"}`), &badArgs); err != nil {
		t.Fatalf("lenient Unmarshal failed: %v", err)
	}
	if badArgs.ToolInput != nil || badArgs.CWD != "/w" {
		t.Fatalf("lenient fallback = (input=%v, cwd=%q)", badArgs.ToolInput, badArgs.CWD)
	}
}
