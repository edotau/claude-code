package responses_test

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

func TestStreamRoundTripAndTruncation(t *testing.T) {
	c := responses.New()
	var buf bytes.Buffer
	enc := c.NewStreamEncoder(&buf)
	u := meter.Usage{InputTokens: 6, OutputTokens: 3}
	events := []msg.StreamEvent{
		{Kind: msg.EventMessageStart, ID: "resp_1", Model: "test-resp"},
		{Kind: msg.EventTextDelta, Index: 0, Text: "ok"},
		{Kind: msg.EventContentStop, Index: 0},
		{Kind: msg.EventToolCallStart, Index: 1, ToolCallID: "c1", ToolName: "fn", ArgsDelta: `{"a":`},
		{Kind: msg.EventToolCallDelta, Index: 1, ArgsDelta: `1}`},
		{Kind: msg.EventContentStop, Index: 1},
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
	if text != "ok" || tool != "fn" || args != `{"a":1}` || stop != msg.StopToolUse || gotUsage != u {
		t.Fatalf("stream mismatch: text=%q tool=%q args=%q stop=%q usage=%+v", text, tool, args, stop, gotUsage)
	}
	trunc := c.NewStreamDecoder(strings.NewReader("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\",\"status\":\"in_progress\"}}\n\n"))
	defer func() { _ = trunc.Close() }()
	if _, err := trunc.Next(); err != nil {
		t.Fatalf("truncated event: %v", err)
	}
	if _, err := trunc.Next(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated stream err = %v, want ErrUnexpectedEOF", err)
	}
}

func readStream(t *testing.T, c *responses.Codec, sse string) (text, tool, args string, stop msg.StopReason, usage meter.Usage) {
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
		if ev.StopReason != "" {
			stop = ev.StopReason
		}
		if ev.Usage != nil {
			usage = *ev.Usage
		}
	}
	return text, tool, args, stop, usage
}
