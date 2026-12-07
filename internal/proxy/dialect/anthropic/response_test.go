package anthropic_test

import (
	"encoding/json"
	"testing"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/proxy/dialect/anthropic"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

func TestResponseRoundTripAndErrors(t *testing.T) {
	c := anthropic.New()
	in := msg.Response{
		ID: "msg_1", Model: "test-model", StopReason: msg.StopToolUse,
		Usage: meter.Usage{InputTokens: 10, OutputTokens: 6, CacheReadTokens: 2, ReasoningTokens: 3},
		Parts: []msg.ContentPart{
			{Kind: msg.PartThinking, Thinking: "plan", Signature: "sig_1"},
			{Kind: msg.PartText, Text: "calling"},
			{Kind: msg.PartToolCall, ToolCallID: "t1", ToolName: "sum", Arguments: json.RawMessage(`{"a":1}`)},
		},
	}
	raw, encRep, err := c.EncodeResponse(in)
	if err != nil || encRep.Count(loss.Dropped) == 0 {
		t.Fatalf("EncodeResponse: err=%v rep=%+v", err, encRep)
	}
	got, _, err := c.DecodeResponse(raw)
	if err != nil || got.ID != in.ID || got.StopReason != msg.StopToolUse || len(got.Parts) != 3 || got.Parts[0].Signature != "sig_1" || got.Usage.InputTokens != 10 {
		t.Fatalf("DecodeResponse: err=%v got=%+v", err, got)
	}
	for _, bad := range []string{"[]", "{bad"} {
		if _, _, err := c.DecodeResponse([]byte(bad)); err == nil {
			t.Fatalf("DecodeResponse(%q) succeeded, want error", bad)
		}
	}
}
