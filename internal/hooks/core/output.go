package core

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

func decisionName(d Decision, askAsDeny bool) string {
	switch {
	case d == Block, d == Ask && askAsDeny:
		return "deny"
	case d == Ask:
		return "ask"
	}
	return ""
}

// claudeStyle is how an agent's Claude-compatible document deviates from Claude's own.
type claudeStyle struct {
	askAsDeny      bool // agent has no ask decision
	allowWithInput bool // an updatedInput on PreToolUse is an explicit allow
}

// claudeInner keeps map-key order on the wire; pointers preserve present-but-empty reasons and maps.
type claudeInner struct {
	AdditionalContext        string          `json:"additionalContext,omitempty"`
	HookEventName            string          `json:"hookEventName"`
	PermissionDecision       string          `json:"permissionDecision,omitempty"`
	PermissionDecisionReason *string         `json:"permissionDecisionReason,omitempty"`
	UpdatedInput             *map[string]any `json:"updatedInput,omitempty"`
	UpdatedToolOutput        *map[string]any `json:"updatedToolOutput,omitempty"`
}

// claudeDoc renders the hookSpecificOutput document with one agent's deviations from Claude's shape.
func claudeDoc(event string, r Result, style claudeStyle) string {
	if r.Stdout != "" {
		return r.Stdout
	}
	inner := claudeInner{AdditionalContext: r.Context}
	if event == "PreToolUse" {
		switch d := decisionName(r.Decision, style.askAsDeny); {
		case d != "":
			inner.PermissionDecision = d
			inner.PermissionDecisionReason = &r.Reason
		case style.allowWithInput && r.UpdatedInput != nil:
			inner.PermissionDecision = "allow"
		}
		if r.UpdatedInput != nil {
			inner.UpdatedInput = &r.UpdatedInput
		}
	}
	if event == "PostToolUse" && r.UpdatedToolOutput != nil {
		inner.UpdatedToolOutput = &r.UpdatedToolOutput
	}
	doc := struct {
		HookSpecificOutput *claudeInner `json:"hookSpecificOutput,omitempty"`
		SystemMessage      string       `json:"systemMessage,omitempty"`
	}{SystemMessage: r.SystemMessage}
	if inner != (claudeInner{}) {
		inner.HookEventName = event
		doc.HookSpecificOutput = &inner
	}
	if doc.HookSpecificOutput == nil && doc.SystemMessage == "" {
		return ""
	}
	b, _ := json.Marshal(doc)
	return string(b)
}

// outputCopilot is Copilot's flat shape; it has no ask, so ask is deny.
func outputCopilot(event string, r Result) string {
	doc := map[string]any{}
	if event == "PreToolUse" {
		if d := decisionName(r.Decision, true); d != "" {
			doc["permissionDecision"] = d
			doc["permissionDecisionReason"] = r.Reason
		}
	}
	if r.Context != "" {
		doc["additionalContext"] = r.Context
	}
	return marshalDoc(doc)
}

// outputGemini is agy's document per event: PreToolUse deny (ask too), PostToolUse {}, start steps, Stop continue.
func outputGemini(event string, r Result) string {
	switch event {
	case "PreToolUse":
		if decisionName(r.Decision, true) == "" {
			return "" // silent, so agy's own gate decides
		}
		return marshalDoc(map[string]any{"decision": "deny", "reason": r.Reason})
	case "PostToolUse":
		return "{}"
	case "SessionStart":
		if r.Context == "" {
			return ""
		}
		step := map[string]any{"systemMessage": map[string]any{"systemMessage": r.Context}}
		return marshalDoc(map[string]any{"injectSteps": []any{step}})
	case "Stop":
		if r.Decision != Block {
			return ""
		}
		return marshalDoc(map[string]any{"decision": "continue", "reason": r.Reason})
	}
	return ""
}

func marshalDoc(doc map[string]any) string {
	if len(doc) == 0 {
		return ""
	}
	b, _ := json.Marshal(doc)
	return string(b)
}

// SupportsAsk requires interactive ask support; OpenCode's builder emits ask, but its plugin blocks on it.
func SupportsAsk(agent string) bool { return agent == AgentClaude }

// Dialect is how one agent reads a hook's output: its document builder and how a direct block reaches it.
type Dialect struct {
	Build    func(event string, r Result) string
	JSONDeny bool // a direct block is the document on stdout with exit 0, not exit 2
}

// DialectOf is the named agent's Dialect; any other name gets Claude's.
func DialectOf(name string) Dialect {
	switch name {
	case AgentCodex:
		return Dialect{Build: outputCodex}
	case AgentCopilot:
		return Dialect{Build: outputCopilot}
	case AgentGemini:
		return Dialect{Build: outputGemini, JSONDeny: true}
	}
	return Dialect{Build: func(event string, r Result) string { return claudeDoc(event, r, claudeStyle{}) }}
}

// Emit writes a merged Result and returns the exit code; a block with no JSON channel or a PreToolUse write failure is exit 2.
func Emit(name, event string, r Result, stdout, stderr io.Writer) int {
	build := DialectOf(name).Build
	if r.Stderr != "" {
		fmt.Fprintln(stderr, r.Stderr)
	}
	if r.ExitCode != 0 {
		return r.ExitCode
	}
	if r.Decision == Block && event != "PreToolUse" && !DialectOf(name).JSONDeny {
		fmt.Fprintln(stderr, strings.TrimSpace(r.Reason))
		return ExitBlock
	}
	if out := build(event, r); out != "" {
		if _, err := fmt.Fprintln(stdout, out); err != nil {
			fmt.Fprintf(stderr, "hook: write output: %v\n", err)
			if event != "PreToolUse" {
				return ExitProceed
			}
			return ExitBlock
		}
	}
	return ExitProceed
}

// outputCodex emits one Claude-schema JSON document: ask becomes deny and updatedInput on PreToolUse is an allow.
func outputCodex(event string, r Result) string {
	return claudeDoc(event, r, claudeStyle{askAsDeny: true, allowWithInput: true})
}

// Decision is a hook's verdict on a tool call; the strictest across groups wins.
type Decision int

const (
	Allow Decision = iota
	Ask
	Block
)

// Verdict words a Result reports for a decision; a hand-back is held, refused or passed, never both.
const (
	VerdictBlock   = "block"
	VerdictAsk     = "ask"
	VerdictRewrite = "rewrite"
	VerdictHeld    = "held"
	VerdictRefused = "refused"
	VerdictPassed  = "passed"
)

// Result is what one handler contributes to its event; the dispatcher merges them and an agent builder renders it.
type Result struct {
	Decision      Decision
	Reason        string
	Context       string // model-visible additionalContext
	SystemMessage string // user-visible note
	UpdatedInput  map[string]any
	// UpdatedToolOutput replaces a tool's output before the model sees it; only Claude's PostToolUse renders it.
	UpdatedToolOutput map[string]any
	Stdout            string // raw stdout: only the worktree group may set it
	Stderr            string
	ExitCode          int // non-zero exit other than 2; honored only from the worktree group
	// Rule and Verdict name what decided, for telemetry only; empty fills from the module and the decision.
	Rule, Verdict string
	// Legs are per-step times under fixed code-constant names, for telemetry only.
	Legs map[string]time.Duration
	// Floor marks a block no leaf loosening may allow: code floor, settings deny, dispatch deny, a failed gate.
	Floor bool
}

// Runner is one handler bound to an event.
type Runner func(*Input) Result

// ExitResult maps a helper's exit code and stderr text to a Result: 2 blocks with the text, other codes pass through.
func ExitResult(code int, stderr string) Result {
	stderr = strings.TrimSpace(stderr)
	switch code {
	case ExitProceed:
		return Result{Stderr: stderr}
	case ExitBlock:
		return Result{Decision: Block, Reason: stderr}
	}
	return Result{Stderr: stderr, ExitCode: code}
}

// WithStderr returns r with err's text appended to its stderr; a nil err returns r unchanged.
func WithStderr(r Result, err error) Result {
	if err != nil {
		r.Stderr = strings.TrimSpace(r.Stderr + "\n" + err.Error())
	}
	return r
}

// JoinNonEmpty joins the non-empty parts with sep.
func JoinNonEmpty(sep string, parts ...string) string {
	return strings.Join(slices.DeleteFunc(slices.Clone(parts), func(p string) bool { return p == "" }), sep)
}

// JoinContext joins the non-empty context blocks into one additionalContext text.
func JoinContext(blocks ...string) string { return JoinNonEmpty("\n\n", blocks...) }
