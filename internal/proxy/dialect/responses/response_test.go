package responses_test

import (
	"encoding/json"
	"testing"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/proxy/dialect/responses"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

func TestResponseRoundTripAndErrors(t *testing.T) {
	c := responses.New()
	in := msg.Response{
		ID: "resp_1", Model: "test-resp", StopReason: msg.StopMaxTokens,
		Usage: meter.Usage{InputTokens: 12, OutputTokens: 8, CacheReadTokens: 4, ReasoningTokens: 3},
		Parts: []msg.ContentPart{
			{Kind: msg.PartThinking, Thinking: "plan"},
			{Kind: msg.PartText, Text: "partial"},
			{Kind: msg.PartToolCall, ToolCallID: "c1", ToolName: "fn", Arguments: json.RawMessage(`{"a":1}`)},
		},
	}
	raw, _, err := c.EncodeResponse(in)
	if err != nil {
		t.Fatalf("EncodeResponse: %v", err)
	}
	got, _, err := c.DecodeResponse(raw)
	if err != nil || got.ID != in.ID || got.StopReason != msg.StopMaxTokens || got.Usage != in.Usage || len(got.Parts) != 3 {
		t.Fatalf("DecodeResponse: err=%v got=%+v", err, got)
	}
	for _, bad := range []string{"[]", "{bad"} {
		if _, _, err := c.DecodeResponse([]byte(bad)); err == nil {
			t.Fatalf("DecodeResponse(%q) succeeded, want error", bad)
		}
	}
}
