package gemini_test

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
	"github.com/edotau/claude-code/internal/proxy/dialect/gemini"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

func TestRequestRoundTripAndToolIdentity(t *testing.T) {
	c := gemini.New()
	in := msg.Request{
		System: []msg.ContentPart{{Kind: msg.PartText, Text: "sys"}},
		Messages: []msg.Message{
			{Role: msg.RoleUser, Parts: []msg.ContentPart{{Kind: msg.PartText, Text: "hi"}}},
			{Role: msg.RoleAssistant, Parts: []msg.ContentPart{{Kind: msg.PartToolCall, ToolCallID: "c1", ToolName: "lookup", Arguments: json.RawMessage(`{"q":"go"}`)}}},
			{Role: msg.RoleUser, Parts: []msg.ContentPart{{Kind: msg.PartToolResult, ToolCallID: "c1", Text: "ok"}}},
		},
		Tools:      []msg.ToolDef{{Name: "lookup", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		ToolChoice: &msg.ToolChoice{Mode: "tool", Name: "lookup"},
		MaxTokens:  256,
		Thinking:   &msg.ThinkingConfig{Enabled: true, BudgetTokens: 512, Effort: route.EffortMedium},
	}
	raw, _, err := c.EncodeRequest(in)
	if err != nil || c.Wire() != route.WireGemini {
		t.Fatalf("EncodeRequest: err=%v wire=%q", err, c.Wire())
	}
	got, _, err := c.DecodeRequest(raw)
	if err != nil || len(got.System) != 1 || got.MaxTokens != 256 || len(got.Messages) != 3 || got.Messages[2].Parts[0].ToolName != "lookup" {
		t.Fatalf("DecodeRequest: err=%v got=%+v", err, got)
	}
	if got.ToolChoice == nil || got.ToolChoice.Name != "lookup" || got.Thinking == nil || got.Thinking.BudgetTokens != 512 || got.Thinking.Effort != route.EffortMedium {
		t.Fatalf("decoded choice/thinking mismatch: %+v %+v", got.ToolChoice, got.Thinking)
	}
	// Omitted functionCall/functionResponse IDs are synthesized and correlated in conversation order.
	noID := `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"fn","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"fn","response":{"ok":true}}}]}]}`
	synth, rep, err := c.DecodeRequest([]byte(noID))
	if err != nil || synth.Messages[0].Parts[0].ToolCallID == "" || synth.Messages[0].Parts[0].ToolCallID != synth.Messages[1].Parts[0].ToolCallID || rep.Count(loss.Degraded) == 0 {
		t.Fatalf("call ID synthesis failed: err=%v rep=%+v msgs=%+v", err, rep, synth.Messages)
	}
	for _, bad := range []string{"null", "{bad"} {
		if _, _, err := c.DecodeRequest([]byte(bad)); err == nil {
			t.Fatalf("DecodeRequest(%q) succeeded, want error", bad)
		}
	}
}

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

func TestStreamRoundTripAndTruncation(t *testing.T) {
	c := gemini.New()
	var buf bytes.Buffer
	enc := c.NewStreamEncoder(&buf)
	u := meter.Usage{InputTokens: 8, OutputTokens: 4}
	for _, ev := range []msg.StreamEvent{
		{Kind: msg.EventMessageStart, ID: "r1", Model: "test-gemini"},
		{Kind: msg.EventTextDelta, Index: 0, Text: "hi"},
		{Kind: msg.EventToolCallStart, Index: 1, ToolCallID: "c1", ToolName: "fn", ArgsDelta: `{"x":`},
		{Kind: msg.EventToolCallDelta, Index: 1, ArgsDelta: `1}`},
		{Kind: msg.EventContentStop, Index: 1},
		{Kind: msg.EventMessageDelta, StopReason: msg.StopToolUse, Usage: &u},
		{Kind: msg.EventMessageStop},
	} {
		if err := enc.Write(ev); err != nil {
			t.Fatalf("Write(%s): %v", ev.Kind, err)
		}
	}
	_ = enc.Close()
	dec := c.NewStreamDecoder(bytes.NewReader(buf.Bytes()))
	defer func() { _ = dec.Close() }()
	var text, toolName, args string
	var stop msg.StopReason
	var gotUsage meter.Usage
	for ev, err := dec.Next(); !errors.Is(err, io.EOF); ev, err = dec.Next() {
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		text += ev.Text
		if ev.Kind == msg.EventToolCallStart {
			toolName, args = ev.ToolName, ev.ArgsDelta
		}
		if ev.Usage != nil {
			gotUsage = *ev.Usage
		}
		if ev.StopReason != "" {
			stop = ev.StopReason
		}
	}
	if text != "hi" || toolName != "fn" || args != `{"x":1}` || stop != msg.StopToolUse || gotUsage != u {
		t.Fatalf("stream mismatch: text=%q tool=%q args=%q stop=%q usage=%+v", text, toolName, args, stop, gotUsage)
	}
	trunc := c.NewStreamDecoder(strings.NewReader("data: {\"candidates\":[{\"index\":0,\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"cut\"}]}}]}\n\n"))
	defer func() { _ = trunc.Close() }()
	_, _ = trunc.Next()
	_, _ = trunc.Next()
	if _, err := trunc.Next(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated stream err = %v, want ErrUnexpectedEOF", err)
	}
}
