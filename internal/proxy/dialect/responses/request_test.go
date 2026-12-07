package responses_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/dialect/responses"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

func TestRequestRoundTripAndErrors(t *testing.T) {
	c := responses.New()
	in := msg.Request{
		Model:  "test-resp",
		System: []msg.ContentPart{{Kind: msg.PartText, Text: "sys"}},
		Messages: []msg.Message{
			{Role: msg.RoleUser, Parts: []msg.ContentPart{{Kind: msg.PartText, Text: "hi"}}},
			{Role: msg.RoleAssistant, Parts: []msg.ContentPart{
				{Kind: msg.PartThinking, Thinking: "plan"},
				{Kind: msg.PartToolCall, ToolCallID: "c1", ToolName: "fn", Arguments: json.RawMessage(`{"a":1}`)},
			}},
			{Role: msg.RoleTool, Parts: []msg.ContentPart{{Kind: msg.PartToolResult, ToolCallID: "c1", Text: "fail", IsError: true}}},
		},
		Tools:      []msg.ToolDef{{Name: "fn", InputSchema: json.RawMessage(`{"type":"object"}`), Strict: true}},
		ToolChoice: &msg.ToolChoice{Mode: "tool", Name: "fn"},
		MaxTokens:  512,
		Stop:       []string{"STOP"},
		Thinking:   &msg.ThinkingConfig{Enabled: true, Effort: route.EffortLow},
	}
	raw, encRep, err := c.EncodeRequest(in)
	if err != nil || c.Wire() != route.WireResponses || encRep.Count(loss.Dropped) == 0 || encRep.Count(loss.Degraded) == 0 {
		t.Fatalf("EncodeRequest: err=%v wire=%q rep=%+v", err, c.Wire(), encRep)
	}
	got, _, err := c.DecodeRequest(raw)
	if err != nil || got.Model != in.Model || got.MaxTokens != 512 || len(got.System) != 1 || len(got.Messages) != 4 || !got.Tools[0].Strict {
		t.Fatalf("DecodeRequest: err=%v got=%+v", err, got)
	}
	if got.ToolChoice == nil || got.ToolChoice.Name != "fn" || got.Thinking == nil || got.Thinking.Effort != route.EffortLow || !strings.HasPrefix(got.Messages[3].Parts[0].Text, "[tool error]") {
		t.Fatalf("decoded fields mismatch: choice=%+v thinking=%+v tool=%+v", got.ToolChoice, got.Thinking, got.Messages[3].Parts)
	}
	if sh, _, err := c.DecodeRequest([]byte(`{"model":"m","input":"hello"}`)); err != nil || len(sh.Messages) != 1 || sh.Messages[0].Parts[0].Text != "hello" {
		t.Fatalf("string input decode mismatch: %+v, %v", sh, err)
	}
	for _, bad := range []string{"null", "{bad"} {
		if _, _, err := c.DecodeRequest([]byte(bad)); err == nil {
			t.Fatalf("DecodeRequest(%q) succeeded, want error", bad)
		}
	}
}
