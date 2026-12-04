package shared_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

func TestObjectParseTakeExtrasMerge(t *testing.T) {
	for _, bad := range []string{"null", "[]", `"str"`, "{bad"} {
		if _, err := shared.Parse([]byte(bad)); err == nil {
			t.Fatalf("Parse(%q) succeeded, want error", bad)
		}
	}
	obj, err := shared.Parse([]byte(`{"model":"m1","extra_k":42}`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	var model string
	if err := obj.Take("model", &model); err != nil || model != "m1" {
		t.Fatalf("Take(model) = %q, %v", model, err)
	}
	var rep, mergeRep loss.Report
	extras := obj.Extras(route.WireAnthropic, &rep)
	if string(extras["anthropic.extra_k"]) != "42" || rep.Count(loss.Extra) != 1 {
		t.Fatalf("Extras = %v, rep = %+v", extras, rep)
	}
	extras["openai.seed"] = json.RawMessage(`7`)
	out := map[string]any{"model": "m2"}
	shared.Merge(out, extras, route.WireAnthropic, &mergeRep)
	if out["model"] != "m2" || out["extra_k"] == nil || mergeRep.Count(loss.Dropped) != 1 {
		t.Fatalf("Merge out = %v, rep = %+v", out, mergeRep)
	}
}

func TestProvenanceArgumentsAndImageURL(t *testing.T) {
	tagged := shared.Tagged(route.WireAnthropic, json.RawMessage(`{"x":1}`))
	if string(shared.Original(tagged, route.WireAnthropic)) != `{"x":1}` || !shared.Foreign(tagged, route.WireOpenAI) {
		t.Fatal("wire provenance check failed")
	}
	rawArgs := shared.Arguments("not-json")
	var rep loss.Report
	wrapped := shared.ObjectArgs(rawArgs, route.WireGemini, &rep)
	if shared.ArgumentText(rawArgs) != "not-json" || rep.Count(loss.Degraded) != 1 || !bytes.Contains(wrapped, []byte(`"_raw_arguments"`)) {
		t.Fatalf("arguments round-trip/wrap failed: %s %+v", wrapped, rep)
	}
	var img msg.ContentPart
	shared.ReadImageURL(&img, "data:image/png;base64,AAAA")
	if img.MediaType != "image/png" || img.Data != "AAAA" || shared.ImageURL(img) != "data:image/png;base64,AAAA" {
		t.Fatalf("image data URL round-trip failed: %+v", img)
	}
}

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
