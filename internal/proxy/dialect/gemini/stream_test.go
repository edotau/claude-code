package gemini_test

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/proxy/dialect/gemini"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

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
