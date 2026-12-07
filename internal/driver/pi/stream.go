package pi

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// event is one JSONL record of `pi --mode rpc`; only the fields the parser reads are decoded.
type event struct {
	Type         string          `json:"type"`
	ID           string          `json:"id"`
	Aborted      bool            `json:"aborted"`
	ToolCallID   string          `json:"toolCallId"`
	ToolName     string          `json:"toolName"`
	Args         json.RawMessage `json:"args"`
	IsError      bool            `json:"isError"`
	Command      string          `json:"command"`
	Success      *bool           `json:"success"`
	Error        string          `json:"error"`
	Reason       string          `json:"reason"`
	ErrorMessage string          `json:"errorMessage"`
	FinalError   string          `json:"finalError"`
	Result       *struct {
		Details json.RawMessage `json:"details"`
	} `json:"result"`
	Message *struct {
		Role         string          `json:"role"`
		StopReason   string          `json:"stopReason"`
		ErrorMessage string          `json:"errorMessage"`
		Usage        piUsage         `json:"usage"`
		Content      json.RawMessage `json:"content"`
	} `json:"message"`
	Update *struct {
		Type  string          `json:"type"`
		Delta json.RawMessage `json:"delta"`
	} `json:"assistantMessageEvent"`
}

// piUsage is one assistant message's usage; output already counts reasoning.
type piUsage struct {
	Input, Output, CacheRead, CacheWrite, Reasoning int64
}

// state folds one run's events into the facts the success rule needs; it never reads the exit code.
type state struct {
	text, thinking strings.Builder
	msgDeltas      bool // the current assistant message streamed text deltas
	open           map[string]bool
	stop, errMsg   string // the last assistant message_end decides the run
	sawAssistant   bool
	settled        bool
	aborted        bool
	rejected       string
	session        string
	usage          meter.Usage
	handback       json.RawMessage // arguments of the last successful handback call, after Pi's validation
}

func newState() *state { return &state{open: map[string]bool{}} }

// handle folds one raw line and returns the normalized messages it produced.
func (s *state) handle(line []byte, now time.Time) []subagents.StreamMsg {
	var ev event
	if err := json.Unmarshal(line, &ev); err != nil {
		return nil // a non-JSON line is diagnostics, not protocol
	}
	switch ev.Type {
	case "agent_start", "turn_start", "message_start", "message_update", "tool_execution_start", "auto_retry_start":
		s.settled = false // work after a settle voids it; only a later agent_settled settles the run
	}
	msgs := s.apply(ev)
	for i := range msgs {
		msgs[i].Timestamp, msgs[i].Raw = now, line
		if msgs[i].SessionID == "" {
			msgs[i].SessionID = s.session
		}
	}
	return msgs
}

func (s *state) apply(ev event) []subagents.StreamMsg {
	switch ev.Type {
	case "session":
		s.session = ev.ID
		return []subagents.StreamMsg{{Kind: subagents.StreamStatus, Text: "session started"}}
	case "message_update":
		return s.update(ev)
	case "message_end":
		return s.messageEnd(ev)
	case "tool_execution_start":
		s.open[ev.ToolCallID] = true
		return []subagents.StreamMsg{{Kind: subagents.StreamToolUse, ToolName: ev.ToolName, Text: clip(string(ev.Args), 200)}}
	case "tool_execution_end":
		delete(s.open, ev.ToolCallID)
		if ev.ToolName == handbackTool && !ev.IsError && ev.Result != nil && json.Valid(ev.Result.Details) {
			s.handback = ev.Result.Details
		}
		return []subagents.StreamMsg{{Kind: subagents.StreamToolResult, ToolName: ev.ToolName, Text: toolOutcome(ev.IsError)}}
	case "auto_retry_start", "compaction_start", "compaction_end", "auto_retry_end":
		return []subagents.StreamMsg{{Kind: subagents.StreamStatus, Text: strings.TrimSpace(ev.Type + " " + ev.Reason + ev.ErrorMessage + ev.FinalError)}}
	case "response":
		return s.response(ev)
	case "agent_settled":
		s.settled, s.aborted = true, ev.Aborted
		return []subagents.StreamMsg{{Kind: subagents.StreamDone, Text: "settled"}}
	}
	return nil
}

func toolOutcome(isErr bool) string {
	if isErr {
		return "error"
	}
	return "ok"
}

// response handles the prompt acknowledgement; a rejected prompt never settles.
func (s *state) response(ev event) []subagents.StreamMsg {
	if ev.Command != "prompt" || ev.Success == nil || *ev.Success {
		return nil
	}
	s.rejected = ev.Error
	if s.rejected == "" {
		s.rejected = "pi rpc prompt rejected"
	}
	return []subagents.StreamMsg{{Kind: subagents.StreamError, Text: s.rejected}}
}

func (s *state) update(ev event) []subagents.StreamMsg {
	if ev.Update == nil {
		return nil
	}
	switch ev.Update.Type {
	case "text_delta":
		d := deltaText(ev.Update.Delta)
		if d != "" && !s.msgDeltas {
			s.sep()
		}
		s.msgDeltas = s.msgDeltas || d != ""
		s.text.WriteString(d)
		return []subagents.StreamMsg{{Kind: subagents.StreamText, Text: d}}
	case "thinking_delta":
		d := deltaText(ev.Update.Delta)
		s.thinking.WriteString(d)
		return []subagents.StreamMsg{{Kind: subagents.StreamThinking, Text: d}}
	}
	return nil
}

func (s *state) messageEnd(ev event) []subagents.StreamMsg {
	m := ev.Message
	if m == nil || m.Role != "assistant" {
		return nil
	}
	var out []subagents.StreamMsg
	if !s.msgDeltas { // some providers send the text only on message_end
		if t := deltaText(m.Content); t != "" {
			s.sep()
			s.text.WriteString(t)
			out = append(out, subagents.StreamMsg{Kind: subagents.StreamText, Text: t})
		}
	}
	s.msgDeltas, s.sawAssistant = false, true
	s.stop, s.errMsg = m.StopReason, m.ErrorMessage
	u := meter.Usage{InputTokens: m.Usage.Input, OutputTokens: m.Usage.Output, CacheReadTokens: m.Usage.CacheRead,
		CacheWriteTokens: m.Usage.CacheWrite, ReasoningTokens: m.Usage.Reasoning, Requests: 1}
	s.usage = s.usage.Add(u)
	return append(out, subagents.StreamMsg{Kind: subagents.StreamUsage, Usage: &u})
}

// sep separates one assistant message's text from the previous message's.
func (s *state) sep() {
	if s.text.Len() > 0 {
		s.text.WriteString("\n\n")
	}
}

// deltaText reads a string or an array of text blocks, the two shapes Pi sends.
func deltaText(raw json.RawMessage) string {
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return str
	}
	var blocks []struct{ Type, Text string }
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var b strings.Builder
	for _, bl := range blocks {
		if bl.Type == "text" {
			b.WriteString(bl.Text)
		}
	}
	return b.String()
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// answer is the handback call's arguments when the model made one, else the streamed text with its trailing JSON.
func (s *state) answer() string {
	if s.handback != nil {
		return string(s.handback)
	}
	return s.text.String()
}

// partial is the text and reasoning streamed so far, kept on any cutoff.
func (s *state) partial() string {
	if s.thinking.Len() == 0 {
		return s.text.String()
	}
	return "[thinking]\n" + s.thinking.String() + "\n\n" + s.text.String()
}

// verdict applies the success rule: settled, not aborted, last stop reason stop, no open tool call.
func (s *state) verdict() (status.DispatchStatus, status.ErrorKind, string) {
	switch {
	case s.rejected != "":
		return status.DispatchFailed, status.ErrFatal, s.rejected
	case !s.settled:
		return status.DispatchFailed, status.ErrTransient, "pi stream ended before agent_settled"
	case s.aborted:
		return status.DispatchCanceled, status.ErrCanceled, "pi run aborted"
	case !s.sawAssistant:
		return status.DispatchFailed, status.ErrFatal, "pi settled without an assistant message"
	case s.stop == "error":
		return status.DispatchFailed, classify(s.errMsg), clip(s.errMsg, 500)
	case s.stop != "stop" && (s.stop != "toolUse" || s.handback == nil): // a terminating handback ends on toolUse
		return status.DispatchFailed, status.ErrFatal, fmt.Sprintf("pi last stop reason %q, want stop", s.stop)
	case len(s.open) > 0:
		return status.DispatchFailed, status.ErrFatal, fmt.Sprintf("%d tool call(s) still open at settle", len(s.open))
	}
	return status.DispatchOK, "", ""
}

// classify maps a provider error message to an error kind by its usual markers.
func classify(msg string) status.ErrorKind {
	m := strings.ToLower(msg)
	has := func(subs ...string) bool {
		for _, x := range subs {
			if strings.Contains(m, x) {
				return true
			}
		}
		return false
	}
	switch {
	case has("401", "403", "unauthorized", "forbidden", "api key"):
		return status.ErrAuth
	case has("429", "rate limit", "rate_limit"):
		return status.ErrRateLimit
	case has("quota", "insufficient", "billing"):
		return status.ErrQuota
	case has("context length", "context window", "too long", "maximum context"):
		return status.ErrContext
	case has("timeout", "timed out", "500", "502", "503", "504", "overloaded", "connection", "econn"):
		return status.ErrTransient
	}
	return status.ErrFatal
}
