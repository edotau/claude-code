package gemini

import (
	"bytes"
	"encoding/json"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
)

// Budget ceilings per level, from the budgets clients send for low and medium effort; above them is HIGH.
const (
	levelLowMax    = 2048
	levelMediumMax = 8192
)

// FitThinking rewrites a thinkingBudget as a thinkingLevel for a model that rejects budgets, and drops
// includeThoughts when a non-level model receives thinkingBudget=0 (which Vertex rejects with 400).
func (*Codec) FitThinking(body []byte, mode route.ThinkingMode) ([]byte, loss.Report) {
	var rep loss.Report
	if !bytes.Contains(body, []byte(`"thinkingBudget"`)) {
		return body, rep
	}
	var doc, gen, think map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil || json.Unmarshal(doc["generationConfig"], &gen) != nil ||
		json.Unmarshal(gen["thinkingConfig"], &think) != nil {
		return body, rep
	}
	var budget int
	if json.Unmarshal(think["thinkingBudget"], &budget) != nil {
		return body, rep // no budget in the request
	}
	if mode != route.ThinkingLevel {
		return dropZeroBudgetThoughts(body, doc, gen, think, budget)
	}
	delete(think, "thinkingBudget")
	if _, has := think["thinkingLevel"]; !has && budget >= 0 { // a negative budget asks for the model's own default
		think["thinkingLevel"] = json.RawMessage(`"` + levelFor(budget) + `"`)
	}
	out, ok := marshalThinking(doc, gen, think)
	if !ok {
		return body, rep
	}
	shared.Note(&rep, wire, "generationConfig.thinkingConfig.thinkingBudget", loss.Degraded,
		"model takes a thinking level, not a token budget")
	return out, rep
}

func dropZeroBudgetThoughts(
	body []byte, doc, gen, think map[string]json.RawMessage, budget int,
) ([]byte, loss.Report) {
	var rep loss.Report
	if budget != 0 {
		return body, rep
	}
	if _, has := think["includeThoughts"]; !has {
		return body, rep
	}
	delete(think, "includeThoughts")
	out, ok := marshalThinking(doc, gen, think)
	if !ok {
		return body, rep
	}
	shared.Note(&rep, wire, "generationConfig.thinkingConfig.includeThoughts", loss.Degraded,
		"includeThoughts cannot be set when thinkingBudget is 0")
	return out, rep
}

func marshalThinking(doc, gen, think map[string]json.RawMessage) ([]byte, bool) {
	var err error
	if gen["thinkingConfig"], err = json.Marshal(think); err != nil {
		return nil, false
	}
	if doc["generationConfig"], err = json.Marshal(gen); err != nil {
		return nil, false
	}
	out, err := json.Marshal(doc)
	return out, err == nil
}

func levelFor(budget int) string {
	switch {
	case budget <= levelLowMax:
		return "LOW"
	case budget <= levelMediumMax:
		return "MEDIUM"
	}
	return "HIGH"
}
