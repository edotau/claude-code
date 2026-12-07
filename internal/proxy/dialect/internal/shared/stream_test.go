package shared_test

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

func TestSSERoundTripAndSerialOrdering(t *testing.T) {
	var buf bytes.Buffer
	w := shared.NewWriter(&buf)
	if err := w.Raw("msg", "line1\nline2"); err != nil {
		t.Fatalf("Writer.Raw: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Writer.Close: %v", err)
	}
	if err := w.Raw("msg", "after"); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("write after Close = %v, want ErrClosedPipe", err)
	}
	if f, err := shared.NewReader(&buf).Next(); err != nil || f.Event != "msg" || string(f.Data) != "line1\nline2" {
		t.Fatalf("Reader.Next = %+v, %v", f, err)
	}
	var emitted []msg.StreamEvent
	ser := shared.NewSerial(func(ev msg.StreamEvent) error { emitted = append(emitted, ev); return nil })
	for _, ev := range []msg.StreamEvent{
		{Kind: msg.EventToolCallStart, Index: 2, ToolCallID: "c1", ToolName: "fn"},
		{Kind: msg.EventTextDelta, Index: 0, Text: "deferred"},
		{Kind: msg.EventContentStop, Index: 2},
		{Kind: msg.EventMessageStop},
	} {
		if err := ser.Write(ev); err != nil {
			t.Fatalf("Serial.Write: %v", err)
		}
	}
	if len(emitted) != 5 || emitted[0].Index != 0 || emitted[2].Kind != msg.EventTextDelta || emitted[2].Index != 1 {
		t.Fatalf("unexpected serial order: %+v", emitted)
	}
}
