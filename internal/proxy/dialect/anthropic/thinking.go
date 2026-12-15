package anthropic

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
)

// CapTokens lowers max_tokens above limit; a limit of 0 changes nothing.
func (*Codec) CapTokens(body []byte, limit int) ([]byte, loss.Report) {
	return shared.CapTokens(body, limit, wire, "max_tokens")
}

var adaptiveThinkRaw = []byte(`{"type":"adaptive"}`)

// FitThinking reshapes the top-level thinking field to what mode accepts; other shapes and unknown modes pass as is.
func (*Codec) FitThinking(body []byte, mode route.ThinkingMode) ([]byte, loss.Report) {
	var rep loss.Report
	if !mode.Adaptive() {
		return body, rep
	}
	rawThink, hasThink := shared.TopLevelRaw(body, "thinking")
	if !hasThink || bytes.Equal(bytes.TrimSpace(rawThink), adaptiveThinkRaw) {
		return body, rep
	}
	var think map[string]json.RawMessage
	if json.Unmarshal(rawThink, &think) != nil {
		return body, rep
	}
	var typ string
	_ = json.Unmarshal(think["type"], &typ)
	_, hadBudget := think["budget_tokens"]
	needsEdit := typ == "enabled" || (typ == "adaptive" && hadBudget) || (typ == "disabled" && mode == route.ThinkingAdaptiveOnly)
	if !needsEdit {
		return body, rep
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil {
		return body, rep
	}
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
		delete(doc, "thinking") // the model rejects disabled; without the field it thinks adaptively
		shared.Note(&rep, wire, "thinking.type", loss.Degraded, "model cannot turn thinking off; adaptive thinking runs")
	default:
		return body, rep
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return body, loss.Report{}
	}
	return out, rep
}

// FitParams drops sampling fields for adaptive-thinking models and forced tool use for adaptive-only ones; both 400.
func (*Codec) FitParams(body []byte, mode route.ThinkingMode) ([]byte, loss.Report) {
	var rep loss.Report
	if !mode.Adaptive() || !shared.HasAnyTopLevel(body, "temperature", "top_p", "top_k", "tool_choice") {
		return body, rep
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil {
		return body, rep
	}
	for _, key := range []string{"temperature", "top_p", "top_k"} {
		if _, ok := doc[key]; ok {
			delete(doc, key)
			shared.Note(&rep, wire, key, loss.Dropped, "model rejects sampling parameters")
		}
	}
	var pick choice
	forced := json.Unmarshal(doc["tool_choice"], &pick) == nil && (pick.Type == "any" || pick.Type == "tool")
	if forced && mode == route.ThinkingAdaptiveOnly {
		doc["tool_choice"] = json.RawMessage(`{"type":"auto"}`)
		shared.Note(&rep, wire, "tool_choice", loss.Degraded, "model rejects forced tool use; sent as auto")
	}
	if rep.Empty() {
		return body, rep
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return body, loss.Report{}
	}
	return out, rep
}

// FitSurface strips direct-only Anthropic fields (speed, thread, server code_execution) on serving/gateway surfaces.
func (*Codec) FitSurface(body []byte, surface route.Surface) ([]byte, loss.Report) {
	var rep loss.Report
	if surface != route.SurfaceServing && surface != route.SurfaceGateway {
		return body, rep
	}
	if !needsSurfaceFit(body) {
		return body, rep
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil {
		return body, rep
	}
	for _, key := range []string{"speed", "thread"} {
		if _, ok := doc[key]; ok {
			delete(doc, key)
			shared.Note(&rep, wire, key, loss.Dropped, "surface rejects direct-only field")
		}
	}
	if rawTools, ok := doc["tools"]; ok {
		fitSurfaceTools(doc, rawTools, &rep)
	}
	if rep.Empty() {
		return body, rep
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return body, loss.Report{}
	}
	return out, rep
}

func needsSurfaceFit(body []byte) bool {
	hit := false
	ok := shared.ScanTopLevel(body, func(k, v []byte, _, _ int) bool {
		switch {
		case shared.KeyEquals(k, "speed"), shared.KeyEquals(k, "thread"):
			hit = true
			return false
		case shared.KeyEquals(k, "tools"):
			if bytes.Contains(v, []byte(`"code_execution`)) || bytes.Contains(v, []byte(`"allowed_callers"`)) {
				hit = true
				return false
			}
		}
		return true
	})
	return !ok || hit
}

func fitSurfaceTools(doc map[string]json.RawMessage, rawTools json.RawMessage, rep *loss.Report) {
	var list []map[string]json.RawMessage
	if json.Unmarshal(rawTools, &list) != nil {
		return
	}
	kept := make([]map[string]json.RawMessage, 0, len(list))
	var droppedExec, droppedCallers bool
	for _, item := range list {
		var typ string
		_ = json.Unmarshal(item["type"], &typ)
		if strings.HasPrefix(typ, "code_execution") {
			droppedExec = true
			continue
		}
		if _, ok := item["allowed_callers"]; ok {
			delete(item, "allowed_callers")
			droppedCallers = true
		}
		kept = append(kept, item)
	}
	if !droppedExec && !droppedCallers {
		return
	}
	if droppedExec {
		shared.Note(rep, wire, "tools.code_execution", loss.Dropped, "surface rejects server code_execution tool")
	}
	if droppedCallers {
		shared.Note(rep, wire, "tools.allowed_callers", loss.Dropped, "surface rejects allowed_callers field")
	}
	if len(kept) == 0 {
		delete(doc, "tools")
		return
	}
	if enc, err := json.Marshal(kept); err == nil {
		doc["tools"] = enc
	}
}
