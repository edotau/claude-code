package openai_test

import (
	"encoding/json"
	"testing"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/proxy/dialect/openai"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

func TestResponseRoundTripAndErrors(t *testing.T) {
	c := openai.New()
	in := msg.Response{
		ID: "chatcmpl-1", Model: "test-gpt", StopReason: msg.StopToolUse,
		Usage: meter.Usage{InputTokens: 10, OutputTokens: 20, CacheReadTokens: 3, CacheWriteTokens: 2, ReasoningTokens: 5},
		Parts: []msg.ContentPart{
			{Kind: msg.PartThinking, Thinking: "step"},
			{Kind: msg.PartText, Text: "ok"},
			{Kind: msg.PartToolCall, ToolCallID: "c1", ToolName: "fn", Arguments: json.RawMessage(`{"x":1}`)},
		},
	}
	raw, _, err := c.EncodeResponse(in)
	if err != nil {
		t.Fatalf("EncodeResponse: %v", err)
	}
	got, _, err := c.DecodeResponse(raw)
	if err != nil || got.ID != in.ID || got.StopReason != msg.StopToolUse || got.Usage != in.Usage || len(got.Parts) != 3 {
		t.Fatalf("DecodeResponse: err=%v got=%+v", err, got)
	}
	for _, bad := range []string{`{"choices":[]}`, "null", "{bad"} {
		if _, _, err := c.DecodeResponse([]byte(bad)); err == nil {
			t.Fatalf("DecodeResponse(%q) succeeded, want error", bad)
		}
	}
}
