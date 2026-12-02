package translate

import (
	"encoding/json"
	"testing"
)

func TestAdvisorOf(t *testing.T) {
	t.Parallel()
	body := `{"tools":[{"type":"custom","name":"x"},{"type":"advisor_20260301","name":"advisor",` +
		`"model":"claude-fable-5-2","max_uses":3,"max_tokens":512}]}`
	got := AdvisorOf([]byte(body))
	if got == nil || *got != (Advisor{Model: "claude-fable-5-2", MaxUses: 3, MaxTokens: 512}) {
		t.Fatalf("AdvisorOf = %+v", got)
	}
	for _, b := range []string{`{"tools":[]}`, `{"tools":[{"type":"web_search_20250305","name":"web_search"}]}`,
		`{"tools":[{"type":"custom","name":"advisor"}]}`} {
		if AdvisorOf([]byte(b)) != nil {
			t.Fatalf("AdvisorOf(%s) != nil", b)
		}
	}
}

func TestAddAdvice(t *testing.T) {
	t.Parallel()
	var a Answer
	a.AddAdvice("plan it", "", "")
	a.AddAdvice("cut", "max_tokens", "")
	a.AddAdvice("", "", AdvisorUnavailable)
	a.AddAdvice("", "", AdvisorMaxUses)
	if len(a.Content) != 8 || a.Advices != 2 {
		t.Fatalf("content %d advices %d", len(a.Content), a.Advices)
	}
	if a.Content[0]["name"] != AdvisorName || a.Content[1]["tool_use_id"] != a.Content[0]["id"] {
		t.Fatalf("blocks %v %v", a.Content[0], a.Content[1])
	}
	got := func(i int) string {
		raw, _ := json.Marshal(a.Content[i]["content"])
		return string(raw)
	}
	if got(1) != `{"stop_reason":"end_turn","text":"plan it","type":"advisor_result"}` {
		t.Fatalf("ok content %s", got(1))
	}
	if got(3) != `{"stop_reason":"max_tokens","text":"cut","type":"advisor_result"}` {
		t.Fatalf("max_tokens content %s", got(3))
	}
	if got(7) != `{"error_code":"max_uses_exceeded","type":"advisor_tool_result_error"}` {
		t.Fatalf("error content %s", got(7))
	}
}

func TestAppendAssistantAdvisorHistoryIsText(t *testing.T) {
	t.Parallel()
	blocks := []block{
		{Type: "server_tool_use", ID: "a1", Name: AdvisorName, Input: json.RawMessage(`{}`)},
		{Type: "advisor_tool_result", ToolUseID: "a1", Content: json.RawMessage(`{"type":"advisor_result","text":"plan it"}`)},
		{Type: "server_tool_use", ID: "a2", Name: AdvisorName, Input: json.RawMessage(`{}`)},
		{Type: "advisor_tool_result", ToolUseID: "a2", Content: json.RawMessage(`{"type":"advisor_redacted_result"}`)},
		{Type: "server_tool_use", ID: "a3", Name: AdvisorName, Input: json.RawMessage(`{}`)},
		{Type: "advisor_tool_result", ToolUseID: "a3", Content: json.RawMessage(`{"type":"advisor_tool_result_error"}`)},
	}
	msgs := appendAssistant(nil, blocks, "gpt")
	if len(msgs) != 1 || len(msgs[0].ToolCalls) != 0 {
		t.Fatalf("advisor must leave no call or tool message: %+v", msgs)
	}
	want := "Advisor:\nplan it\n\nAdvisor: (earlier advice, not readable here)"
	if msgs[0].Content != want {
		t.Errorf("content = %q, want %q", msgs[0].Content, want)
	}
}
