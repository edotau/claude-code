package anthropic

import (
	"encoding/json"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
)

// CapTokens lowers max_tokens above limit; a limit of 0 changes nothing.
func (*Codec) CapTokens(body []byte, limit int) ([]byte, loss.Report) {
	return shared.CapTokens(body, limit, wire, "max_tokens")
}

// FitThinking reshapes the top-level thinking field to what mode accepts; other shapes and unknown modes pass as is.
func (*Codec) FitThinking(body []byte, mode route.ThinkingMode) ([]byte, loss.Report) {
	var rep loss.Report
	if !mode.Adaptive() {
		return body, rep
	}
	var doc, think map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil || json.Unmarshal(doc["thinking"], &think) != nil {
		return body, rep
	}
	var typ string
	_ = json.Unmarshal(think["type"], &typ)
	_, hadBudget := think["budget_tokens"]
	switch {
	case typ == "enabled", typ == "adaptive" && hadBudget: // a budget beside adaptive is rejected like enabled
		think["type"] = json.RawMessage(`"adaptive"`)
		delete(think, "budget_tokens")
		enc, err := json.Marshal(think)
		if err != nil {
			return body, rep
		}
		doc["thinking"] = enc
		if hadBudget {
			shared.Note(&rep, wire, "thinking.budget_tokens", loss.Dropped, "model takes adaptive thinking, not a token budget")
		}
	case typ == "disabled" && mode == route.ThinkingAdaptiveOnly:
		delete(doc, "thinking") // the model rejects disabled; leaving the field out is its thinking-off form
	default:
		return body, rep
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return body, loss.Report{}
	}
	return out, rep
}
