package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
)

// reply is the Claude Code hook document; a decision comes only from Result.Permission, never from a handler.
type reply struct {
	Decision           string          `json:"decision,omitempty"`
	Reason             string          `json:"reason,omitempty"`
	HookSpecificOutput *specificOutput `json:"hookSpecificOutput,omitempty"`
	SystemMessage      string          `json:"systemMessage,omitempty"`
}

type specificOutput struct {
	HookEventName      event.HookEvent `json:"hookEventName"`
	PermissionDecision string          `json:"permissionDecision,omitempty"`
	DecisionReason     string          `json:"permissionDecisionReason,omitempty"`
	UpdatedInput       map[string]any  `json:"updatedInput,omitempty"`
	AdditionalContext  string          `json:"additionalContext,omitempty"`
	UpdatedToolOutput  any             `json:"updatedToolOutput,omitempty"`
}

// RenderFor formats res for the calling agent dialect (CLAUDE_CODE_HOOK_AGENT); empty/claude uses Claude Code JSON.
func RenderFor(agent string, res Result) ([]byte, error) {
	switch agent {
	case "codex":
		return renderCodex(res)
	case "gemini":
		return renderGemini(res)
	case "copilot":
		return renderCopilot(res)
	default:
		return encodeLine(withHold(document(res, decisionFor(agent, res)), res), res.Event)
	}
}

// decisionFor is the word an agent's reply takes for the verdict; "" writes none and the agent's own mode decides.
func decisionFor(agent string, res Result) string {
	if res.Event != event.PreToolUse {
		return ""
	}
	claude := agent == "" || agent == "claude"
	switch res.Permission.Verdict {
	case event.VerdictDeny:
		return "deny"
	case event.VerdictAsk:
		if agent == "opencode" {
			if res.PermissionMode == "bypassPermissions" || res.PermissionMode == "dontAsk" {
				return "deny"
			}
			if res.Permission.ForceAsk {
				return "force_ask"
			}
			return "ask"
		}
		if claude || agent == "gemini" || agent == "copilot" {
			return "ask"
		}
		return "deny"
	case event.VerdictAllow:
		if res.Permission.Explicit {
			return "allow"
		}
		if (agent == "codex" || agent == "copilot") && res.Permission.Rule != "" {
			return "allow"
		}
	}
	return ""
}

// renderCodex is the Claude document as codex takes it: allow only with a rewrite, deny needs a non-empty reason.
func renderCodex(res Result) ([]byte, error) {
	res.MaskedOutput = nil
	doc := document(res, decisionFor("codex", res))
	specific := doc.HookSpecificOutput
	if specific != nil && specific.UpdatedInput != nil && specific.PermissionDecision == "" {
		specific.PermissionDecision = "allow"
	}
	if res.Event == event.PreToolUse && specific != nil && specific.PermissionDecision == "allow" && specific.UpdatedInput == nil {
		specific.PermissionDecision, specific.DecisionReason = "", ""
	}
	if res.Event == event.PreToolUse && specific != nil && specific.PermissionDecision == "deny" {
		const askHint = "codex PreToolUse cannot prompt; set SCAN_GATE=auto|off or run manually"
		switch {
		case res.Permission.Verdict == event.VerdictAsk && specific.DecisionReason == "":
			specific.DecisionReason = "approval required (" + askHint + ")"
		case res.Permission.Verdict == event.VerdictAsk:
			specific.DecisionReason += " (" + askHint + ")"
		case specific.DecisionReason == "":
			specific.DecisionReason = "denied by settings.json"
		}
	}
	return encodeLine(withHold(doc, res), res.Event)
}

// renderGemini matches Antigravity's hook dialect: silent PreToolUse allow, {} PostToolUse, injectSteps on start.
func renderGemini(res Result) ([]byte, error) {
	switch res.Event {
	case event.Stop:
		if res.Hold.Hold {
			return encodeLine(reply{Decision: "continue", Reason: res.Hold.Reason}, res.Event)
		}
		return nil, nil
	case event.PreToolUse:
		if d := decisionFor("gemini", res); d == "deny" || d == "ask" {
			if d == "ask" && res.Permission.ForceAsk {
				d = "force_ask"
			}
			return encodeLine(map[string]any{"decision": d, "reason": res.Permission.Reason}, res.Event)
		}
		return nil, nil
	case event.PostToolUse:
		return []byte("{}\n"), nil
	case event.SessionStart, event.UserPromptSubmit:
		msg := strings.TrimSpace(res.AdditionalContext)
		if s := strings.TrimSpace(res.SystemMessage); s != "" {
			msg = strings.TrimSpace(msg + "\n\n" + s)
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

// renderCopilot is Copilot's flat document: a decision and its reason, and the context text.
func renderCopilot(res Result) ([]byte, error) {
	doc := map[string]any{}
	if res.Event == event.Stop && res.Hold.Hold {
		doc["decision"], doc["reason"] = "block", res.Hold.Reason
	}
	if decision := decisionFor("copilot", res); decision != "" {
		doc["permissionDecision"] = decision
		if res.Permission.Reason != "" {
			doc["permissionDecisionReason"] = res.Permission.Reason
		}
	}
	ctxText := strings.TrimSpace(res.AdditionalContext)
	if copilotFoldsSystemMessage(res.Event) {
		if sys := strings.TrimSpace(res.SystemMessage); sys != "" {
			ctxText = strings.TrimSpace(ctxText + "\n\n" + sys)
		}
	}
	if ctxText != "" {
		doc["additionalContext"] = ctxText
	}
	if len(doc) == 0 {
		return nil, nil
	}
	return encodeLine(doc, res.Event)
}

func copilotFoldsSystemMessage(ev event.HookEvent) bool {
	switch ev {
	case event.SessionStart, event.UserPromptSubmit, event.PostToolUse, event.PostToolUseFailure:
		return true
	}
	return false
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

// withHold adds the Stop hold as Claude, Codex and OpenCode take it: decision block, its reason, and a notice.
func withHold(doc reply, res Result) reply {
	if res.Event != event.Stop {
		return doc
	}
	if res.Hold.Hold {
		doc.Decision, doc.Reason = "block", res.Hold.Reason
	}
	if res.Hold.Notice != "" {
		doc.SystemMessage = strings.TrimSpace(doc.SystemMessage + "\n" + res.Hold.Notice)
	}
	return doc
}

// Render returns one JSON line; a result with no effect renders as "{}", which Claude Code reads as "continue".
func Render(res Result) ([]byte, error) {
	return RenderFor("", res)
}

// document builds the Claude Code reply with the decision word the calling agent's dialect takes.
func document(res Result, decision string) reply {
	doc := reply{SystemMessage: res.SystemMessage}
	if specific, ok := specificFor(res, decision); ok {
		doc.HookSpecificOutput = &specific
	} else if res.Event == event.SubagentStop && res.AdditionalContext != "" {
		doc.SystemMessage = strings.TrimSpace(doc.SystemMessage + "\n" + res.AdditionalContext)
	}
	return doc
}

// specificFor emits hookSpecificOutput only for events whose schema has it; elsewhere it fails vendor validation.
func specificFor(res Result, decision string) (specificOutput, bool) {
	if !acceptsSpecific(res.Event) {
		return specificOutput{}, false
	}
	out := specificOutput{HookEventName: res.Event, AdditionalContext: res.AdditionalContext}
	if res.Event == event.PreToolUse {
		out.UpdatedInput = res.UpdatedInput
		out.PermissionDecision = decision
		if decision != "" {
			out.DecisionReason = res.Permission.Reason
		}
	}
	if res.Event == event.PostToolUse {
		out.UpdatedToolOutput = res.MaskedOutput
	}
	if out.UpdatedInput == nil && out.AdditionalContext == "" && out.UpdatedToolOutput == nil && decision == "" {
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
