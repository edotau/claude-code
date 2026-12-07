package spawn

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/subagents"
)

const recallLimit = 1024

func (h *handler) dispatchContext(ctx context.Context, in event.HookInput) string {
	// Log the brief's size, not its text: a slow leaf is often a long brief, and this is where that shows.
	h.logger.InfoContext(ctx, "spawn dispatch brief", "session", in.SessionID, "agent", in.AgentName,
		"prompt_chars", utf8.RuneCountInString(in.Prompt))
	note := "Dispatch context: recall relevant decisions and the assigned scope before editing. " +
		"Report changed files and verification evidence; end the handback with UNFIXED: none or UNFIXED: <items>. " +
		"This reminder is advisory."
	if h.recall == nil || ctx.Err() != nil {
		return note
	}
	recall, err := h.recall(ctx, in)
	if err != nil {
		h.logger.WarnContext(ctx, "spawn recall unavailable", "session", in.SessionID, "error", err)
		return note + " Dispatch recall is unavailable; continuing without it."
	}
	recall = strings.TrimSpace(recall)
	if recall == "" {
		return note
	}
	if utf8.RuneCountInString(recall) > recallLimit {
		recall = string([]rune(recall)[:recallLimit-1]) + "…"
	}
	return note + "\n\n" + recall
}

func (h *handler) handback(ctx context.Context, in event.HookInput) string {
	message := lastMessage(in.Raw)
	issue := footerIssue(message)
	schema := "absent"
	if in.Event == event.SubagentStop { // a session's own Stop is not a hand-back
		schema = schemaIssue(message)
	}
	// Log shape, not answer text: handbacks may contain private task material.
	h.logger.InfoContext(ctx, "spawn handback summary", "event", in.Event, "session", in.SessionID,
		"agent", in.AgentName, "message_chars", utf8.RuneCountInString(message), "format", issue, "schema", schema)
	if issue == "ok" && (schema == "ok" || schema == "absent") {
		return ""
	}
	if issue == "ok" {
		return fmt.Sprintf("Handback advisory: the JSON object does not match the Handback schema (%s). "+
			"This does not prevent stopping.", schema)
	}
	return fmt.Sprintf("Handback advisory: %s. End with exactly one nonempty UNFIXED: line "+
		"(%s when nothing remains). This does not prevent stopping.", issue, (subagents.Handback{}).Footer())
}

// Decode fields individually so one wrong-typed extension does not hide a usable last message.
func lastMessage(raw []byte) string {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return ""
	}
	for _, key := range []string{"last_assistant_message", "lastAssistantMessage"} {
		var text string
		if json.Unmarshal(fields[key], &text) == nil && strings.TrimSpace(text) != "" {
			return strings.TrimSpace(text)
		}
	}
	return ""
}

// schemaIssue checks the last JSON object of a hand-back against subagents.Handback: ok, absent, or what is wrong.
func schemaIssue(message string) string {
	lines := strings.Split(message, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if !strings.HasPrefix(strings.TrimSpace(lines[i]), "{") {
			continue
		}
		object := strings.Join(lines[i:], "\n")
		var any map[string]json.RawMessage
		if json.NewDecoder(strings.NewReader(object)).Decode(&any) != nil {
			continue // not the start of an object; an earlier line may be
		}
		strict := json.NewDecoder(strings.NewReader(object))
		strict.DisallowUnknownFields()
		var hb subagents.Handback
		if err := strict.Decode(&hb); err != nil {
			return strings.TrimPrefix(err.Error(), "json: ")
		}
		if !hb.Status.IsValid() {
			return fmt.Sprintf("status %q is not DONE, DONE_WITH_CONCERNS, NEEDS_CONTEXT or BLOCKED", hb.Status)
		}
		return "ok"
	}
	return "absent"
}

func footerIssue(message string) string {
	if message == "" {
		return "no last assistant message was supplied for the formatting check"
	}
	lines := strings.Split(message, "\n")
	markers := 0
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "UNFIXED:") {
			markers++
		}
	}
	if markers != 1 {
		return fmt.Sprintf("expected one UNFIXED: footer, found %d", markers)
	}
	last := strings.TrimSpace(lines[len(lines)-1])
	value, ok := strings.CutPrefix(last, "UNFIXED:")
	if !ok || strings.TrimSpace(value) == "" {
		return "the UNFIXED: footer is empty or is not the final line"
	}
	return "ok"
}
