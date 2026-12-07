package gemini_test

import (
	"encoding/json"
	"testing"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/dialect/gemini"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

func TestRequestRoundTripAndToolIdentity(t *testing.T) {
	c := gemini.New()
	in := msg.Request{
		System: []msg.ContentPart{{Kind: msg.PartText, Text: "sys"}},
		Messages: []msg.Message{
			{Role: msg.RoleUser, Parts: []msg.ContentPart{{Kind: msg.PartText, Text: "hi"}}},
			{Role: msg.RoleAssistant, Parts: []msg.ContentPart{{Kind: msg.PartToolCall, ToolCallID: "c1", ToolName: "lookup", Arguments: json.RawMessage(`{"q":"go"}`)}}},
			{Role: msg.RoleUser, Parts: []msg.ContentPart{{Kind: msg.PartToolResult, ToolCallID: "c1", Text: "ok"}}},
		},
		Tools:      []msg.ToolDef{{Name: "lookup", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		ToolChoice: &msg.ToolChoice{Mode: "tool", Name: "lookup"},
		MaxTokens:  256,
		Thinking:   &msg.ThinkingConfig{Enabled: true, BudgetTokens: 512, Effort: route.EffortMedium},
	}
	raw, _, err := c.EncodeRequest(in)
	if err != nil || c.Wire() != route.WireGemini {
		t.Fatalf("EncodeRequest: err=%v wire=%q", err, c.Wire())
	}
	got, _, err := c.DecodeRequest(raw)
	if err != nil || len(got.System) != 1 || got.MaxTokens != 256 || len(got.Messages) != 3 || got.Messages[2].Parts[0].ToolName != "lookup" {
		t.Fatalf("DecodeRequest: err=%v got=%+v", err, got)
	}
	if got.ToolChoice == nil || got.ToolChoice.Name != "lookup" || got.Thinking == nil || got.Thinking.BudgetTokens != 512 || got.Thinking.Effort != route.EffortMedium {
		t.Fatalf("decoded choice/thinking mismatch: %+v %+v", got.ToolChoice, got.Thinking)
	}
	// Omitted functionCall/functionResponse IDs are synthesized and correlated in conversation order.
	noID := `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"fn","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"fn","response":{"ok":true}}}]}]}`
	synth, rep, err := c.DecodeRequest([]byte(noID))
	if err != nil || synth.Messages[0].Parts[0].ToolCallID == "" || synth.Messages[0].Parts[0].ToolCallID != synth.Messages[1].Parts[0].ToolCallID || rep.Count(loss.Degraded) == 0 {
		t.Fatalf("call ID synthesis failed: err=%v rep=%+v msgs=%+v", err, rep, synth.Messages)
	}
	for _, bad := range []string{"null", "{bad"} {
		if _, _, err := c.DecodeRequest([]byte(bad)); err == nil {
			t.Fatalf("DecodeRequest(%q) succeeded, want error", bad)
		}
	}
}
