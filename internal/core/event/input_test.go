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

	var precedence event.HookInput
	if err := json.Unmarshal([]byte(`{"tool_name":"","toolName":"Read","tool_response":null,"toolResult":"ok","cwd":false}`), &precedence); err != nil {
		t.Fatalf("precedence Unmarshal failed: %v", err)
	}
	if precedence.ToolName != "" || precedence.ToolResponse != nil {
		t.Fatalf("precedence = (tool=%q, resp=%v), want empty string and nil", precedence.ToolName, precedence.ToolResponse)
	}
}

func TestToolWriteAndIsAgentDialects(t *testing.T) {
	for _, name := range []string{"invoke_subagent", "spawn_agent"} {
		if !(event.HookInput{ToolName: name}).IsAgent() {
			t.Fatalf("expected %s to satisfy IsAgent", name)
		}
	}
	cases := []struct {
		name  string
		input map[string]any
		whole bool
		text  string
		edits int
		all   bool
	}{
		{"antigravity write", map[string]any{"Content": "hello"}, true, "hello", 0, false},
		{"copilot write", map[string]any{"file_text": "world"}, true, "world", 0, false},
		{"antigravity edit", map[string]any{"Target": "a", "Replacement": "b"}, false, "", 1, true},
		{"antigravity multi", map[string]any{"Edits": []any{map[string]any{"Target": "a", "Replacement": "b"}}}, false, "", 1, true},
		{"opencode edit", map[string]any{"oldString": "a", "newString": "b", "replaceAll": true}, false, "", 1, true},
		{"copilot edit", map[string]any{"old_str": "a", "new_str": "b"}, false, "", 1, false},
	}
	for _, tc := range cases {
		w, ok := (event.HookInput{ToolInput: tc.input}).ToolWrite()
		if !ok {
			t.Fatalf("%s: ToolWrite returned ok=false", tc.name)
		}
		if w.Whole != tc.whole || w.Content != tc.text || len(w.Edits) != tc.edits {
			t.Fatalf("%s: ToolWrite = %+v", tc.name, w)
		}
		if tc.edits > 0 && (w.Edits[0].Old != "a" || w.Edits[0].New != "b" || w.Edits[0].All != tc.all) {
			t.Fatalf("%s: edit = %+v", tc.name, w.Edits[0])
		}
	}
}

func TestApplyPatchAndCopilotTools(t *testing.T) {
	if !(event.HookInput{ToolName: "create"}).IsWrite() || !(event.HookInput{ToolName: "view"}).IsRead() {
		t.Fatal("expected create=IsWrite and view=IsRead")
	}
	update := event.HookInput{
		ToolName: "apply_patch",
		ToolInput: map[string]any{
			"command": "*** Begin Patch\n*** Update File: internal/hooks/scan/source.go\n@@\n line1\n-old\n+new\n*** End Patch",
		},
	}
	if !update.IsWrite() || update.ToolPath() != "internal/hooks/scan/source.go" {
		t.Fatalf("update patch = write:%v path:%q", update.IsWrite(), update.ToolPath())
	}
	w, ok := update.ToolWrite()
	if !ok || w.Whole || len(w.Edits) != 1 || w.Edits[0].Old != "line1\nold" || w.Edits[0].New != "line1\nnew" {
		t.Fatalf("update ToolWrite = %+v, %v", w, ok)
	}
	add := event.HookInput{
		ToolName:  "apply_patch",
		ToolInput: map[string]any{"input": "*** Begin Patch\n*** Add File: a.txt\n+one\n+two\n*** End Patch"},
	}
	w, ok = add.ToolWrite()
	if !ok || !w.Whole || w.Content != "one\ntwo" {
		t.Fatalf("add ToolWrite = %+v, %v", w, ok)
	}
}
