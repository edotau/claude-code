package openai_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/dialect/openai"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

func TestRequestRoundTripAndErrors(t *testing.T) {
	c := openai.New()
	in := msg.Request{
		Model:  "test-gpt",
		System: []msg.ContentPart{{Kind: msg.PartText, Text: "sys"}},
		Messages: []msg.Message{
			{Role: msg.RoleUser, Parts: []msg.ContentPart{{Kind: msg.PartText, Text: "hi"}}},
			{Role: msg.RoleAssistant, Parts: []msg.ContentPart{{Kind: msg.PartToolCall, ToolCallID: "c1", ToolName: "fn", Arguments: json.RawMessage(`{"a":1}`)}}},
			{Role: msg.RoleTool, Parts: []msg.ContentPart{{Kind: msg.PartToolResult, ToolCallID: "c1", Text: "boom", IsError: true}}},
		},
		Tools:      []msg.ToolDef{{Name: "fn", InputSchema: json.RawMessage(`{"type":"object"}`), Strict: true}},
		ToolChoice: &msg.ToolChoice{Mode: "any"},
		MaxTokens:  128,
		Stop:       []string{"END"},
		Stream:     true,
		Thinking:   &msg.ThinkingConfig{Enabled: true, BudgetTokens: 200, Effort: route.EffortHigh},
	}
	raw, encRep, err := c.EncodeRequest(in)
	if err != nil || c.Wire() != route.WireOpenAI || encRep.Count(loss.Dropped) == 0 || encRep.Count(loss.Degraded) == 0 {
		t.Fatalf("EncodeRequest: err=%v wire=%q rep=%+v", err, c.Wire(), encRep)
	}
	got, _, err := c.DecodeRequest(raw)
	if err != nil || got.Model != in.Model || got.MaxTokens != 128 || !got.Stream || len(got.Messages) != 3 || !got.Tools[0].Strict {
		t.Fatalf("DecodeRequest: err=%v got=%+v", err, got)
	}
	if got.ToolChoice == nil || got.ToolChoice.Mode != "any" || got.Thinking == nil || got.Thinking.Effort != route.EffortHigh || !strings.HasPrefix(got.Messages[2].Parts[0].Text, "[tool error]") {
		t.Fatalf("decoded fields mismatch: choice=%+v thinking=%+v tool=%+v", got.ToolChoice, got.Thinking, got.Messages[2].Parts)
	}
	legacy, _, err := c.DecodeRequest([]byte(`{"model":"m","max_tokens":64,"stop":"HALT","messages":[{"role":"user","content":"ok"}]}`))
	if err != nil || legacy.MaxTokens != 64 || len(legacy.Stop) != 1 || legacy.Stop[0] != "HALT" {
		t.Fatalf("legacy decode mismatch: %+v, %v", legacy, err)
	}
	for _, bad := range []string{"null", "{bad"} {
		if _, _, err := c.DecodeRequest([]byte(bad)); err == nil {
			t.Fatalf("DecodeRequest(%q) succeeded, want error", bad)
		}
	}
}
