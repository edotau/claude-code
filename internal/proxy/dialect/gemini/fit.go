package gemini

import (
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

// FitThinking rewrites a thinkingBudget as a thinkingLevel for a model that rejects budgets; other modes pass.
func (*Codec) FitThinking(body []byte, mode route.ThinkingMode) ([]byte, loss.Report) {
	var rep loss.Report
	if mode != route.ThinkingLevel {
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
	delete(think, "thinkingBudget")
	if _, has := think["thinkingLevel"]; !has && budget >= 0 { // a negative budget asks for the model's own default
		think["thinkingLevel"] = json.RawMessage(`"` + levelFor(budget) + `"`)
	}
	var err error
	if gen["thinkingConfig"], err = json.Marshal(think); err != nil {
		return body, rep
	}
	if doc["generationConfig"], err = json.Marshal(gen); err != nil {
		return body, rep
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return body, rep
	}
	shared.Note(&rep, wire, "generationConfig.thinkingConfig.thinkingBudget", loss.Degraded,
		"model takes a thinking level, not a token budget")
	return out, rep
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
