package gemini_test

import (
	"encoding/json"
	"testing"

	"github.com/edotau/claude-code/internal/core/loss"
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

func TestFitThinkingZeroBudgetAndLevel(t *testing.T) {
	c := gemini.New()
	in := []byte(`{"generationConfig":{"thinkingConfig":{"includeThoughts":true,"thinkingBudget":0}}}`)
	out, rep := c.FitThinking(in, "")
	if rep.Count(loss.Degraded) == 0 {
		t.Fatalf("expected degraded loss note for zero-budget includeThoughts")
	}
	var doc struct {
		Gen struct {
			Think map[string]any `json:"thinkingConfig"`
		} `json:"generationConfig"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, has := doc.Gen.Think["includeThoughts"]; has {
		t.Fatalf("includeThoughts remained in %s", out)
	}
	if _, has := doc.Gen.Think["thinkingBudget"]; !has {
		t.Fatalf("thinkingBudget unexpectedly removed from %s", out)
	}
	// ThinkingLevel models still convert thinkingBudget into thinkingLevel.
	lvlIn := []byte(`{"generationConfig":{"thinkingConfig":{"thinkingBudget":4096}}}`)
	lvlOut, lvlRep := c.FitThinking(lvlIn, route.ThinkingLevel)
	if lvlRep.Count(loss.Degraded) == 0 || !json.Valid(lvlOut) {
		t.Fatalf("level FitThinking failed: out=%s rep=%+v", lvlOut, lvlRep)
	}
	if err := json.Unmarshal(lvlOut, &doc); err != nil || doc.Gen.Think["thinkingLevel"] != "MEDIUM" {
		t.Fatalf("level thinkingConfig = %+v, err=%v", doc.Gen.Think, err)
	}
}
