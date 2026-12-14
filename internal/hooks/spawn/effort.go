package spawn

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

const (
	recallLimit  = 1024
	handbackTail = 256 << 10 // transcript bytes read from the end to find a hand-back
	handbackTool = "SubagentHandback"
	briefFloor   = 40 // runes; a shorter prompt is a short in-session ask, not a brief
)

func (h *handler) dispatchContext(ctx context.Context, in event.HookInput) string {
	// Log the brief's size, not its text: a slow leaf is often a long brief, and this is where that shows.
	missing := missingBrief(in.Prompt)
	h.logger.InfoContext(ctx, "spawn dispatch brief", "session", in.SessionID, "agent", in.AgentName,
		"prompt_chars", utf8.RuneCountInString(in.Prompt), "brief_missing", len(missing))
	note := "Dispatch context: recall relevant decisions and the assigned scope before editing. " +
		"Report changed files and verification evidence as one JSON object of this shape: " + HandbackShape() +
		" End the handback with UNFIXED: none or UNFIXED: <items>. This reminder is advisory."
	if len(missing) > 0 {
		note += "\n\nBrief advisory: the prompt names no " + strings.Join(missing, ", ") +
			" (shape: docs/templates/brief.md). This reminder is advisory."
	}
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

// missingBrief is empty for a prompt too short to be a brief, so a one-line ask is not nagged.
func missingBrief(prompt string) []string {
	if utf8.RuneCountInString(strings.TrimSpace(prompt)) < briefFloor {
		return nil
	}
	return subagents.BriefText(prompt).Brief().Missing()
}

// HandbackShape is marshalled from subagents.Handback, so the shape a leaf is shown is the one SubagentStop checks.
func HandbackShape() string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // the placeholders use angle brackets; escaped they read as \u003c
	err := enc.Encode(subagents.Handback{
		Status: status.HandbackDone, Summary: "<what was done>", Files: []string{"<path>"},
		Verify: []string{"<command> -> <result>"}, Unfixed: []string{},
		NeedsOwns:    []string{"<path outside owns>"},
		Changes:      []subagents.Change{{File: "<path>", Line: 1, What: "<edit>", Assumption: "<why it is safe>"}},
		SubtreeIndex: []subagents.SubtreeEntry{{Path: "<dir>", Summary: "<what it does>", Interface: []string{"[file:symbol]"}}},
	})
	if err != nil {
		return "{}"
	}
	return strings.TrimSpace(b.String())
}

func (h *handler) handback(ctx context.Context, in event.HookInput) string {
	message := lastMessage(in)
	issue := footerIssue(message)
	schema, detail := "absent", ""
	if in.Event == event.SubagentStop { // a session's own Stop is not a hand-back
		schema, detail = schemaIssue(message, subagents.BriefText(in.Prompt).Brief().DoneCheck != "")
	}
	// Log shape, not answer text: handbacks may contain private task material.
	h.logger.InfoContext(ctx, "spawn handback summary", "event", in.Event, "session", in.SessionID,
		"agent", in.AgentName, "message_chars", utf8.RuneCountInString(message), "format", issue, "schema", schema)
	advisory := formatHandbackAdvisory(issue, schema, detail)
	if in.Event == event.SubagentStop {
		if adv := verifyHandback(ctx, h.jev, in.AgentName, in.Prompt, message); adv != "" {
			if advisory == "" {
				advisory = adv
			} else {
				advisory += "\n" + adv
			}
		}
	}
	return advisory
}

func formatHandbackAdvisory(issue, schema, detail string) string {
	if issue == "ok" && schema == "unverified" {
		return "Handback advisory: edits reported without verification. Check the changed revision independently."
	}
	if issue == "ok" && (schema == "ok" || schema == "absent") {
		return ""
	}
	if issue == "ok" {
		return fmt.Sprintf("Handback advisory: the JSON object does not match the Handback schema (%s). "+
			"This does not prevent stopping.", detail)
	}
	return fmt.Sprintf("Handback advisory: %s. End with exactly one nonempty UNFIXED: line "+
		"(%s when nothing remains). This does not prevent stopping.", issue, (subagents.Handback{}).Footer())
}

// Decode fields individually so one wrong-typed extension does not hide a usable last message.
func lastMessage(in event.HookInput) string {
	if text := strings.TrimSpace(in.LastAssistantMessage); text != "" {
		return text
	}
	// A report sent through the SubagentHandback tool leaves that field empty; the subagent's transcript holds it.
	if in.AgentTranscriptPath != "" {
		return transcriptHandback(fsx.Tail(in.AgentTranscriptPath, handbackTail))
	}
	return ""
}

// transcriptHandback is the newest assistant row's SubagentHandback message, or its text when it called no such tool.
func transcriptHandback(tail string) string {
	rows := strings.Split(strings.TrimSpace(tail), "\n")
	for _, raw := range slices.Backward(rows) {
		var row struct {
			Type    string `json:"type"`
			Message struct {
				Content []struct {
					Type  string `json:"type"`
					Name  string `json:"name"`
					Text  string `json:"text"`
					Input struct {
						Message string `json:"message"`
					} `json:"input"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(raw), &row) != nil || row.Type != "assistant" {
			continue
		}
		var text []string
		for _, b := range row.Message.Content {
			if b.Type == "tool_use" && b.Name == handbackTool {
				return strings.TrimSpace(b.Input.Message)
			}
			if b.Type == "text" {
				text = append(text, b.Text)
			}
		}
		if joined := strings.TrimSpace(strings.Join(text, "\n")); joined != "" {
			return joined
		}
	}
	return ""
}

// schemaIssue checks a hand-back's final JSON object against subagents.Handback. The code is a closed word that is
// safe to log; the detail quotes the reply and goes only into the advisory.
func schemaIssue(message string, checkRequested bool) (code, detail string) {
	object, found := finalObject(message)
	if !found {
		return "absent", ""
	}
	strict := json.NewDecoder(strings.NewReader(object))
	strict.DisallowUnknownFields()
	var hb subagents.Handback
	if err := strict.Decode(&hb); err != nil {
		return "bad_field", strings.TrimPrefix(err.Error(), "json: ")
	}
	if !hb.Status.IsValid() {
		return "bad_status", fmt.Sprintf("status %q is not DONE, DONE_WITH_CONCERNS, NEEDS_CONTEXT or BLOCKED", hb.Status)
	}
	if checkRequested && hb.Status.Done() && len(hb.Changes) > 0 && strings.TrimSpace(strings.Join(hb.Verify, "")) == "" {
		return "unverified", "missing verification"
	}
	return "ok", ""
}

// finalObject is the JSON object a hand-back ends with: only the footer line and a code fence may follow it.
func finalObject(message string) (string, bool) {
	body := strings.TrimSpace(message)
	if i := strings.LastIndex(body, "\n"); i >= 0 && strings.HasPrefix(strings.TrimSpace(body[i+1:]), "UNFIXED:") {
		body = strings.TrimSpace(body[:i])
	}
	body = strings.TrimSpace(strings.TrimSuffix(body, "```"))
	lines := strings.Split(body, "\n")
	for i, line := range lines { // forward, so the outermost object is tried before its own nested lines
		if !strings.HasPrefix(strings.TrimSpace(line), "{") {
			continue
		}
		rest := strings.Join(lines[i:], "\n")
		dec := json.NewDecoder(strings.NewReader(rest))
		var any map[string]json.RawMessage
		if dec.Decode(&any) == nil && strings.TrimSpace(rest[dec.InputOffset():]) == "" {
			return rest, true // an object quoted earlier in the prose never ends where the hand-back ends
		}
	}
	return "", false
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
