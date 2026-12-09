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

func TestHookInputAntigravityInvocationAliases(t *testing.T) {
	var in event.HookInput
	raw := `{"conversationId":"conv-1","workspacePaths":["/repo"],"lastUserInput":"hello agy","modelName":"gemini-2.5-pro","invocationNum":0}`
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}
	if in.SessionID != "conv-1" || in.CWD != "/repo" || in.Prompt != "hello agy" || in.Model != "gemini-2.5-pro" {
		t.Fatalf("aliases = (session=%q, cwd=%q, prompt=%q, model=%q)", in.SessionID, in.CWD, in.Prompt, in.Model)
	}
	if in.InvocationNum == nil || *in.InvocationNum != 0 {
		t.Fatalf("InvocationNum = %v, want 0", in.InvocationNum)
	}
	var snake event.HookInput
	if err := json.Unmarshal([]byte(`{"invocation_num":2}`), &snake); err != nil {
		t.Fatalf("Unmarshal snake failed: %v", err)
	}
	if snake.InvocationNum == nil || *snake.InvocationNum != 2 {
		t.Fatalf("snake InvocationNum = %v, want 2", snake.InvocationNum)
	}
	var plain event.HookInput
	if err := json.Unmarshal([]byte(`{"prompt":"plain"}`), &plain); err != nil {
		t.Fatalf("Unmarshal plain failed: %v", err)
	}
	if plain.InvocationNum != nil {
		t.Fatalf("plain InvocationNum = %v, want nil", *plain.InvocationNum)
	}
}
