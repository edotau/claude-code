package anthropic_test

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/proxy/dialect/anthropic"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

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
