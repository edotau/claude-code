package anthropic_test

import (
	"encoding/json"
	"testing"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/dialect/anthropic"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

func TestRequestRoundTripAndErrors(t *testing.T) {
	c := anthropic.New()
	in := msg.Request{
		Model:  "test-model",
		System: []msg.ContentPart{{Kind: msg.PartText, Text: "sys"}},
		Messages: []msg.Message{
			{Role: msg.RoleUser, Parts: []msg.ContentPart{{Kind: msg.PartText, Text: "hi"}}},
			{Role: msg.RoleAssistant, Parts: []msg.ContentPart{{Kind: msg.PartToolCall, ToolCallID: "t1", ToolName: "sum", Arguments: json.RawMessage(`{"a":1}`)}}},
			{Role: msg.RoleTool, Parts: []msg.ContentPart{{Kind: msg.PartToolResult, ToolCallID: "t1", Text: "err", IsError: true}}},
		},
		Tools:      []msg.ToolDef{{Name: "sum", InputSchema: json.RawMessage(`{"type":"object"}`), Strict: true}},
		ToolChoice: &msg.ToolChoice{Mode: "tool", Name: "sum"},
		Thinking:   &msg.ThinkingConfig{Enabled: true, BudgetTokens: 1024, Effort: route.EffortHigh},
		Extra:      map[string]json.RawMessage{"anthropic.custom": json.RawMessage(`42`), "openai.seed": json.RawMessage(`7`)},
	}
	raw, encRep, err := c.EncodeRequest(in)
	if err != nil || c.Wire() != route.WireAnthropic || encRep.Count(loss.Dropped) < 2 {
		t.Fatalf("EncodeRequest: err=%v wire=%q rep=%+v", err, c.Wire(), encRep)
	}
	got, _, err := c.DecodeRequest(raw)
	if err != nil || got.Model != in.Model || got.MaxTokens <= 0 || len(got.Messages) != 3 || string(got.Extra["anthropic.custom"]) != "42" {
		t.Fatalf("DecodeRequest: err=%v got=%+v", err, got)
	}
	if got.ToolChoice == nil || got.ToolChoice.Name != "sum" || got.Thinking == nil || got.Thinking.BudgetTokens != 1024 || !got.Messages[2].Parts[0].IsError {
		t.Fatalf("decoded fields mismatch: choice=%+v thinking=%+v tool=%+v", got.ToolChoice, got.Thinking, got.Messages[2].Parts)
	}
	for _, bad := range []string{"null", "{bad"} {
		if _, _, err := c.DecodeRequest([]byte(bad)); err == nil {
			t.Fatalf("DecodeRequest(%q) succeeded, want error", bad)
		}
	}
}
