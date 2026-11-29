// Package secrets masks vault values and credential shapes in tool output and ended transcripts.
package secrets

import (
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/redact"
)

// VaultWait gives up on the vault read with a quarter of the budget left, so a stalled keyring never skips masking.
var VaultWait = func() time.Duration { s, _ := core.SpecOf("secrets-out"); return core.BudgetOf(s) * 3 / 4 }

// maskSocket is the proxy's mask socket; a test binary gets none, so stubbed values are never sent to a live proxy.
var maskSocket = func() string {
	if testing.Testing() {
		return ""
	}
	return redact.SocketPath()
}

// proxyWait bounds the call's one mask-socket request; a slow or absent proxy leaves the vault path its full budget.
const proxyWait = 50 * time.Millisecond

const shapesOnlyMsg = "claude-code: secrets-out: vault values could not be loaded (%s); only credential-shaped text was masked"

const shapesOnlyNote = "claude-code: secrets-out: vault values unavailable; masked credential shapes only"

// Out (PostToolUse Bash) masks vault values and credential shapes at the same length; other calls return nothing.
func Out(in *core.Input) core.Result {
	resp, ok := in.Field("tool_response").(map[string]any)
	if !ok {
		return core.Result{}
	}
	texts := map[string]string{}
	for _, key := range []string{"stdout", "stderr"} {
		if text, ok := resp[key].(string); ok && len(text) >= redact.MinLen { // no vault value is shorter
			texts[key] = text
		}
	}
	if len(texts) == 0 {
		return core.Result{}
	}
	keys := slices.Sorted(maps.Keys(texts))
	parts := make([][]byte, len(keys))
	for i, key := range keys {
		parts[i] = []byte(texts[key])
	}
	hits, note, msg := maskParts(parts)
	var updated map[string]any
	for i, key := range keys {
		if hits[i] > 0 {
			if updated == nil {
				updated = maps.Clone(resp)
			}
			updated[key] = string(parts[i]) // only a string that held a value changes; other keys, types and absence stay
		}
	}
	return core.Result{UpdatedToolOutput: updated, Stderr: note, SystemMessage: msg}
}

// maskParts sends every stream in one proxy request; on any miss all of them take today's vault path instead.
func maskParts(parts [][]byte) (hits []int, note, msg string) {
	if hits, ok := redact.ProxyMask(maskSocket(), parts, proxyWait); ok {
		return hits, "", ""
	}
	mask, note, msg := outputMask()
	hits = make([]int, len(parts))
	for i, p := range parts {
		hits[i] = mask(p)
	}
	return hits, note, msg
}

// outputMask masks values and shapes; vault unreadable or slow: shapes alone, a note, a message once a minute.
func outputMask() (mask func([]byte) int, note, msg string) {
	m, cause, announce := redact.SharedWithin(VaultWait())
	if cause != "" {
		note = shapesOnlyNote
		if announce {
			msg = fmt.Sprintf(shapesOnlyMsg, cause)
		}
	}
	return m.Mask, note, msg
}
