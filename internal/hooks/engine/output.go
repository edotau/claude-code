package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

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
	UpdatedToolOutput any             `json:"updatedToolOutput,omitempty"`
}

// RenderFor formats res for the calling agent dialect (HARNESS_HOOK_AGENT); empty/claude uses Claude Code JSON.
func RenderFor(agent string, res Result) ([]byte, error) {
	switch agent {
	case "gemini":
		return renderGemini(res)
	case "copilot":
		return renderCopilot(res)
	default:
		return Render(res)
	}
}

// renderGemini matches Antigravity's hook dialect: silent PreToolUse allow, {} PostToolUse, injectSteps on start.
func renderGemini(res Result) ([]byte, error) {
	switch res.Event {
	case event.PreToolUse:
		return nil, nil // silent so Antigravity's own gate decides; "{}" is treated as an empty deny decision
	case event.PostToolUse:
		return []byte("{}\n"), nil
	case event.SessionStart:
		msg := res.AdditionalContext
		if msg == "" {
			msg = res.SystemMessage
		}
		if msg == "" {
			return nil, nil
		}
		doc := map[string]any{"injectSteps": []any{map[string]any{"systemMessage": map[string]any{"systemMessage": msg}}}}
		return encodeLine(doc, res.Event)
	default:
		return nil, nil
	}
}

func renderCopilot(res Result) ([]byte, error) {
	if res.AdditionalContext == "" {
		return nil, nil
	}
	return encodeLine(map[string]any{"additionalContext": res.AdditionalContext}, res.Event)
}

func encodeLine(doc any, ev event.HookEvent) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return nil, fmt.Errorf("render %s hook reply: %w", ev, err)
	}
	return buf.Bytes(), nil
}

// Render returns one JSON line; a result with no effect renders as "{}", which Claude Code reads as "continue".
func Render(res Result) ([]byte, error) {
	doc := reply{SystemMessage: res.SystemMessage}
	if specific, ok := specificFor(res); ok {
		doc.HookSpecificOutput = &specific
	} else if res.Event == event.SubagentStop && res.AdditionalContext != "" {
		// SubagentStop has no context channel, so a hand-back advisory would be dropped; show it as a notice.
		doc.SystemMessage = strings.TrimSpace(doc.SystemMessage + "\n" + res.AdditionalContext)
	}
	return encodeLine(doc, res.Event)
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
	if out.UpdatedInput == nil && out.AdditionalContext == "" && out.UpdatedToolOutput == nil {
		return specificOutput{}, false
	}
	return out, true
}

func acceptsSpecific(ev event.HookEvent) bool {
	switch ev {
	case event.SessionStart, event.UserPromptSubmit, event.PreToolUse, event.PostToolUse, event.PostToolUseFailure,
		event.SubagentStart:
		return true
	}
	return false
}
