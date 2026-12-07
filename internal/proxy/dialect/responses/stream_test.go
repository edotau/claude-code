package responses_test

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/proxy/dialect/responses"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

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
