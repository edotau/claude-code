package engine

import (
	"maps"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/core/event"
)

// contextSeparator divides one module's context from the next; its bytes count against the shared budget.
const contextSeparator = "\n\n"

// cutMarker ends a module's context that did not fit, so the reader knows text is missing; it counts in the budget.
const cutMarker = "\n[hook context cut at the shared budget]"

// composeInput gives the next handler the tool input as rewritten so far, on a copy no other handler holds.
func composeInput(in event.HookInput, res Result) event.HookInput {
	if res.UpdatedInput != nil {
		in.ToolInput = maps.Clone(res.UpdatedInput)
		return in
	}
	in.ToolInput = maps.Clone(in.ToolInput)
	return in
}

// mergeDecision folds one decision into the result and returns the context bytes that module added.
func mergeDecision(res Result, d event.HookDecision, toolInput map[string]any, budget int) (Result, int) {
	if res.Event == event.PreToolUse && len(d.UpdatedInput) > 0 {
		res.UpdatedInput = rewriteInput(res.UpdatedInput, toolInput, d.UpdatedInput)
	}
	if d.MaskedOutput != nil {
		res.MaskedOutput = d.MaskedOutput
	}
	if d.SystemMessage != "" && res.SystemMessage != "" {
		res.SystemMessage += "\n"
	}
	res.SystemMessage += d.SystemMessage
	text, added := appendWithin(res.AdditionalContext, d.AdditionalContext, budget)
	res.AdditionalContext = text
	return res, added
}

// rewriteInput applies a partial patch per key over the latest full input; a later module wins on a shared key.
func rewriteInput(rewritten, original, patch map[string]any) map[string]any {
	base := rewritten
	if base == nil {
		base = original
	}
	next := make(map[string]any, len(base)+len(patch))
	maps.Copy(next, base)
	maps.Copy(next, patch)
	return next
}

// appendWithin adds text up to the remaining budget, cutting on a rune boundary; earlier modules keep their bytes.
func appendWithin(have, add string, budget int) (string, int) {
	if add == "" {
		return have, 0
	}
	separator := ""
	if have != "" {
		separator = contextSeparator
	}
	room := budget - len(have) - len(separator)
	if room <= 0 {
		return have, 0
	}
	if len(add) > room {
		if room <= len(cutMarker) {
			return have, 0
		}
		add = cutToRune(add, room-len(cutMarker)) + cutMarker
	}
	if add == "" {
		return have, 0
	}
	return have + separator + add, len(add)
}

// cutToRune returns at most limit bytes of s without splitting a UTF-8 sequence.
func cutToRune(s string, limit int) string {
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}
