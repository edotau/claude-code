package upstream

import "strings"

// overflowPhrase is the wording Copilot and Claude Code both read as a context overflow they compact and retry on.
const overflowPhrase = "prompt is too long"

// OverflowWording leads a context-overflow error's message with overflowPhrase, whatever words the upstream used.
func OverflowWording(ce *CallError, message string) string {
	if ce == nil || ce.Kind != ErrContext || strings.HasPrefix(strings.ToLower(message), overflowPhrase) {
		return message
	}
	return overflowPhrase + ": " + message
}
