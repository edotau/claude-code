package anthropic_test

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

func TestStreamRoundTripAndTruncation(t *testing.T) {
	c := anthropic.New()
	var buf bytes.Buffer
	enc := c.NewStreamEncoder(&buf)
	uStart, uEnd := meter.Usage{InputTokens: 10, OutputTokens: 1}, meter.Usage{InputTokens: 10, OutputTokens: 5}
	for _, ev := range []msg.StreamEvent{
		{Kind: msg.EventMessageStart, ID: "msg_1", Model: "test-model", Usage: &uStart},
		{Kind: msg.EventTextDelta, Index: 0, Text: "hello"},
		{Kind: msg.EventContentStop, Index: 0},
		{Kind: msg.EventMessageDelta, StopReason: msg.StopEndTurn, Usage: &uEnd},
		{Kind: msg.EventMessageStop},
	} {
		if err := enc.Write(ev); err != nil {
			t.Fatalf("Write(%s): %v", ev.Kind, err)
		}
	}
	if err := enc.Write(msg.StreamEvent{Kind: msg.EventTextDelta, Text: "late"}); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("write after stop = %v, want ErrClosedPipe", err)
	}
	_ = enc.Close()
	dec := c.NewStreamDecoder(bytes.NewReader(buf.Bytes()))
	defer func() { _ = dec.Close() }()
	var text string
	var stop msg.StopReason
	var usage meter.Usage
	for ev, err := dec.Next(); !errors.Is(err, io.EOF); ev, err = dec.Next() {
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		text += ev.Text
		if ev.StopReason != "" {
			stop = ev.StopReason
		}
		if ev.Usage != nil {
			usage = *ev.Usage
		}
	}
	if text != "hello" || stop != msg.StopEndTurn || usage != uEnd {
		t.Fatalf("stream mismatch: text=%q stop=%q usage=%+v", text, stop, usage)
	}
	trunc := c.NewStreamDecoder(strings.NewReader("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\"}}\n\n"))
	defer func() { _ = trunc.Close() }()
	if _, err := trunc.Next(); err != nil {
		t.Fatalf("first truncated event: %v", err)
	}
	if _, err := trunc.Next(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated stream err = %v, want ErrUnexpectedEOF", err)
	}
}
