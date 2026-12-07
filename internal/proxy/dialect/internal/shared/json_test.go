package shared_test

import (
	"bytes"
	"encoding/json"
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
