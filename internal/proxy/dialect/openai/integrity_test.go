package openai_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/meter"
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

func TestStreamRoundTripAndTruncation(t *testing.T) {
	c := openai.New()
	var buf bytes.Buffer
	enc := c.NewStreamEncoder(&buf)
	u := meter.Usage{InputTokens: 9, OutputTokens: 4}
	events := []msg.StreamEvent{
		{Kind: msg.EventMessageStart, ID: "chatcmpl-1", Model: "test-gpt"},
		{Kind: msg.EventTextDelta, Index: 0, Text: "hi"},
		{Kind: msg.EventToolCallStart, Index: 1, ToolCallID: "c1", ToolName: "fn", ArgsDelta: `{"k":`},
		{Kind: msg.EventToolCallDelta, Index: 1, ArgsDelta: `1}`},
		{Kind: msg.EventMessageDelta, StopReason: msg.StopToolUse, Usage: &u},
		{Kind: msg.EventMessageStop},
	}
	for _, ev := range events {
		if err := enc.Write(ev); err != nil {
			t.Fatalf("Write(%s): %v", ev.Kind, err)
		}
	}
	if err := enc.Write(msg.StreamEvent{Kind: msg.EventTextDelta, Text: "late"}); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("write after stop = %v, want ErrClosedPipe", err)
	}
	_ = enc.Close()
	text, tool, args, stop, gotUsage := readStream(t, c, buf.String())
	if text != "hi" || tool != "fn" || args != `{"k":1}` || stop != msg.StopToolUse || gotUsage != u {
		t.Fatalf("stream mismatch: text=%q tool=%q args=%q stop=%q usage=%+v", text, tool, args, stop, gotUsage)
	}
	trunc := c.NewStreamDecoder(strings.NewReader("data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"cut\"}}]}\n\n"))
	defer func() { _ = trunc.Close() }()
	for range 2 {
		if _, err := trunc.Next(); err != nil {
			t.Fatalf("truncated event: %v", err)
		}
	}
	if _, err := trunc.Next(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated stream err = %v, want ErrUnexpectedEOF", err)
	}
}

func readStream(t *testing.T, c *openai.Codec, sse string) (text, tool, args string, stop msg.StopReason, usage meter.Usage) {
	t.Helper()
	dec := c.NewStreamDecoder(strings.NewReader(sse))
	defer func() { _ = dec.Close() }()
	for ev, err := dec.Next(); !errors.Is(err, io.EOF); ev, err = dec.Next() {
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		text, args = text+ev.Text, args+ev.ArgsDelta
		if ev.ToolName != "" {
			tool = ev.ToolName
		}
		if ev.Usage != nil {
			usage = *ev.Usage
		}
		if ev.StopReason != "" {
			stop = ev.StopReason
		}
	}
	return text, tool, args, stop, usage
}
