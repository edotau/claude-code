// Package engine parses hook payloads, runs handlers fail-open in registration order and renders the reply.
package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
)

// ParseInput always returns a usable input: bad JSON yields an error plus an input holding only Event and Raw.
func ParseInput(eventName string, raw []byte) (event.HookInput, error) {
	var in event.HookInput
	var err error
	if len(bytes.TrimSpace(raw)) > 0 {
		if err = json.Unmarshal(raw, &in); err != nil {
			err = fmt.Errorf("parse %q hook input: %w", eventName, err)
			in = event.HookInput{}
		}
	}
	in.Raw = bytes.Clone(raw)
	// argv wins over the payload because copilot payloads carry no event key.
	if name := strings.TrimSpace(eventName); name != "" {
		in.Event = event.HookEvent(name)
	}
	in.Event = canonicalEvent(in.Event)
	return shapeForEvent(in), err
}

// canonicalEvent keeps unknown names unchanged so future vendor events still reach handlers that list them.
func canonicalEvent(name event.HookEvent) event.HookEvent {
	if strings.EqualFold(string(name), "PreInvocation") {
		return event.UserPromptSubmit
	}
	// Argv spellings such as copilot's "preToolUse" resolve to the canonical name.
	for _, known := range event.HookEvent("").Known() {
		if strings.EqualFold(string(name), string(known)) {
			return known
		}
	}
	return name
}

// shapeForEvent gives tool events a non-nil ToolInput so handlers and rewrites can index it without a nil check.
func shapeForEvent(in event.HookInput) event.HookInput {
	isToolEvent := in.Event == event.PreToolUse || in.Event == event.PostToolUse || in.Event == event.PostToolUseFailure
	if isToolEvent && in.ToolInput == nil {
		in.ToolInput = map[string]any{}
	}
	return in
}
