package gemini_test

import (
	"encoding/json"
	"testing"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/proxy/dialect/gemini"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

func TestResponseRoundTripAndErrors(t *testing.T) {
	c := gemini.New()
	in := msg.Response{
		ID: "resp_1", Model: "test-gemini", StopReason: msg.StopToolUse,
		Usage: meter.Usage{InputTokens: 20, OutputTokens: 15, CacheReadTokens: 5, ReasoningTokens: 4},
		Parts: []msg.ContentPart{
			{Kind: msg.PartThinking, Thinking: "plan", Signature: "tsig"},
			{Kind: msg.PartText, Text: "done"},
			{Kind: msg.PartToolCall, ToolCallID: "c1", ToolName: "fn", Arguments: json.RawMessage(`{"x":1}`)},
		},
	}
	raw, _, err := c.EncodeResponse(in)
	if err != nil {
		t.Fatalf("EncodeResponse: %v", err)
	}
	got, _, err := c.DecodeResponse(raw)
	if err != nil || got.ID != in.ID || got.StopReason != msg.StopToolUse || got.Usage != in.Usage || len(got.Parts) != 3 || got.Parts[0].Signature != "tsig" {
		t.Fatalf("DecodeResponse: err=%v got=%+v", err, got)
	}
	if blocked, _, err := c.DecodeResponse([]byte(`{"promptFeedback":{"blockReason":"SAFETY"}}`)); err != nil || blocked.StopReason != msg.StopContentFilter {
		t.Fatalf("promptFeedback block = %+v, %v", blocked, err)
	}
	for _, bad := range []string{`{"candidates":[]}`, "[]", "{bad"} {
		if _, _, err := c.DecodeResponse([]byte(bad)); err == nil {
			t.Fatalf("DecodeResponse(%q) succeeded, want error", bad)
		}
	}
}
