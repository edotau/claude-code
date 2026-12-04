package engine

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/edotau/claude-code/internal/core/event"
)

// reply is the Claude Code hook document; it has no permissionDecision field, so no handler can deny or ask.
type reply struct {
	HookSpecificOutput *specificOutput `json:"hookSpecificOutput,omitempty"`
	SystemMessage      string          `json:"systemMessage,omitempty"`
}

type specificOutput struct {
	HookEventName     event.HookEvent `json:"hookEventName"`
	UpdatedInput      map[string]any  `json:"updatedInput,omitempty"`
	AdditionalContext string          `json:"additionalContext,omitempty"`
	UpdatedToolOutput string          `json:"updatedToolOutput,omitempty"`
}

// Render returns one JSON line; a result with no effect renders as "{}", which every agent reads as "continue".
func Render(res Result) ([]byte, error) {
	doc := reply{SystemMessage: res.SystemMessage}
	if specific, ok := specificFor(res); ok {
		doc.HookSpecificOutput = &specific
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // keep rewritten shell commands readable: && and < stay literal
	if err := enc.Encode(doc); err != nil {
		return nil, fmt.Errorf("render %s hook reply: %w", res.Event, err)
	}
	return buf.Bytes(), nil
}

// specificFor emits hookSpecificOutput only for events whose schema has it; elsewhere it fails vendor validation.
func specificFor(res Result) (specificOutput, bool) {
	if !acceptsSpecific(res.Event) {
		return specificOutput{}, false
	}
	out := specificOutput{HookEventName: res.Event, AdditionalContext: res.AdditionalContext}
	if res.Event == event.PreToolUse {
		out.UpdatedInput = res.UpdatedInput
	}
	if res.Event == event.PostToolUse {
		out.UpdatedToolOutput = res.MaskedOutput
	}
	if out.UpdatedInput == nil && out.AdditionalContext == "" && out.UpdatedToolOutput == "" {
		return specificOutput{}, false
	}
	return out, true
}

func acceptsSpecific(ev event.HookEvent) bool {
	switch ev {
	case event.SessionStart, event.UserPromptSubmit, event.PreToolUse, event.PostToolUse, event.SubagentStart:
		return true
	}
	return false
}
