package pi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// event is one JSONL record of `pi --mode rpc`; only the fields the parser reads are decoded.
type event struct {
	Type       string          `json:"type"`
	ID         string          `json:"id"`
	Aborted    bool            `json:"aborted"`
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	Args       json.RawMessage `json:"args"`
	IsError    bool            `json:"isError"`
	Command    string          `json:"command"`
	Method     string          `json:"method"`
	Success    *bool           `json:"success"`
	Data       struct {
		Disposition string `json:"disposition"`
	} `json:"data"`
	Error        string `json:"error"`
	Reason       string `json:"reason"`
	ErrorMessage string `json:"errorMessage"`
	FinalError   string `json:"finalError"`
	Result       *struct {
		Details json.RawMessage `json:"details"`
		Usage   *piUsage        `json:"usage"` // what a compaction spent on its summary
	} `json:"result"`
	Message *struct {
		Role         string       `json:"role"`
		StopReason   string       `json:"stopReason"`
		ErrorMessage string       `json:"errorMessage"`
		Usage        piUsage      `json:"usage"`
		Content      textOrBlocks `json:"content"`
	} `json:"message"`
	Update struct {
		Type  string `json:"type"`
		Delta string `json:"delta"`
	} `json:"assistantMessageEvent"`
}

// textOrBlocks decodes either a plain JSON string (99.9% of Pi deltas) or an array of {type, text} blocks in one pass
// without an intermediate json.RawMessage copy.
type textOrBlocks string

func (t *textOrBlocks) UnmarshalJSON(raw []byte) error {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		inner := raw[1 : len(raw)-1]
		if bytes.IndexByte(inner, '\\') < 0 {
			*t = textOrBlocks(inner)
			return nil
		}
		if s, err := strconv.Unquote(string(raw)); err == nil {
			*t = textOrBlocks(s)
			return nil
		}
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return err
		}
		*t = textOrBlocks(s)
		return nil
	}
	var blocks []struct{ Type, Text string }
	if json.Unmarshal(raw, &blocks) != nil {
		return nil
	}
	var b strings.Builder
	for _, bl := range blocks {
		if bl.Type == "text" {
			b.WriteString(bl.Text)
		}
	}
	*t = textOrBlocks(b.String())
	return nil
}

// piUsage is one assistant message's usage; output already counts reasoning.
type piUsage struct {
	Input, Output, CacheRead, CacheWrite, Reasoning int64
}

// state folds one run's events into the facts the success rule needs; it never reads the exit code.
type state struct {
	ev             event // reused across JSONL lines so json.Unmarshal does not heap-allocate a struct per line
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
	var out []subagents.StreamMsg
	s.handleEach(line, now, func(m subagents.StreamMsg) { out = append(out, m) })
	return out
}

// handleEach folds one raw line and passes each normalized message to emit with zero intermediate slice allocations.
func (s *state) handleEach(line []byte, now time.Time, emit func(subagents.StreamMsg)) {
	s.ev = event{}
	if err := json.Unmarshal(line, &s.ev); err != nil {
		return // a non-JSON line is diagnostics, not protocol
	}
	switch s.ev.Type {
	case "agent_start", "turn_start", "message_start", "message_update", "tool_execution_start", "auto_retry_start":
		s.settled = false // work after a settle voids it; only a later agent_settled settles the run
	}
	send := func(m subagents.StreamMsg) {
		m.Timestamp = now
		if m.Kind != subagents.StreamText && m.Kind != subagents.StreamThinking {
			m.Raw = line
		}
		if m.SessionID == "" {
			m.SessionID = s.session
		}
		emit(m)
	}
	s.applyEach(&s.ev, send)
}

func (s *state) applyEach(ev *event, send func(subagents.StreamMsg)) {
	switch ev.Type {
	case "session":
		s.session = ev.ID
		send(subagents.StreamMsg{Kind: subagents.StreamStatus, Text: "session started"})
	case "message_update":
		s.update(ev, send)
	case "message_end":
		s.messageEnd(ev, send)
	case "tool_execution_start":
		s.open[ev.ToolCallID] = true
		send(subagents.StreamMsg{Kind: subagents.StreamToolUse, ToolName: ev.ToolName, Text: clip(string(ev.Args), 200)})
	case "tool_execution_end":
		delete(s.open, ev.ToolCallID)
		if ev.ToolName == handbackTool && !ev.IsError && ev.Result != nil && json.Valid(ev.Result.Details) {
			s.handback = ev.Result.Details
		}
		send(subagents.StreamMsg{Kind: subagents.StreamToolResult, ToolName: ev.ToolName, Text: toolOutcome(ev.IsError)})
	case "auto_retry_start", "compaction_start", "compaction_end", "auto_retry_end":
		send(subagents.StreamMsg{Kind: subagents.StreamStatus, Text: strings.TrimSpace(ev.Type + " " + ev.Reason + ev.ErrorMessage + ev.FinalError)})
		if ev.Type == "compaction_end" && ev.Result != nil && ev.Result.Usage != nil {
			s.spend(*ev.Result.Usage, send)
		}
	case "response":
		s.response(ev, send)
	case "agent_settled":
		s.settled, s.aborted = true, ev.Aborted
		send(subagents.StreamMsg{Kind: subagents.StreamDone, Text: "settled"})
	}
}

func toolOutcome(isErr bool) string {
	if isErr {
		return "error"
	}
	return "ok"
}

// isDialogUIMethod reports whether an extension_ui_request blocks Pi until extension_ui_response arrives.
func isDialogUIMethod(method string) bool {
	switch method {
	case "select", "confirm", "input", "editor":
		return true
	}
	return false
}

// response handles the prompt acknowledgement; a rejected prompt never settles, and "handled" emits no agent_settled.
func (s *state) response(ev *event, send func(subagents.StreamMsg)) {
	if ev.Command != "prompt" {
		return
	}
	if ev.Success != nil && !*ev.Success {
		s.rejected = ev.Error
		if s.rejected == "" {
			s.rejected = "pi rpc prompt rejected"
		}
		send(subagents.StreamMsg{Kind: subagents.StreamError, Text: s.rejected})
		return
	}
	if ev.ID == "turn-1" && ev.Data.Disposition == "handled" {
		s.settled = true
		send(subagents.StreamMsg{Kind: subagents.StreamDone, Text: "handled"})
	}
}

func (s *state) update(ev *event, send func(subagents.StreamMsg)) {
	switch ev.Update.Type {
	case "text_delta":
		d := ev.Update.Delta
		if d != "" && !s.msgDeltas {
			s.sep()
		}
		s.msgDeltas = s.msgDeltas || d != ""
		s.text.WriteString(d)
		send(subagents.StreamMsg{Kind: subagents.StreamText, Text: d})
	case "thinking_delta":
		d := ev.Update.Delta
		s.thinking.WriteString(d)
		send(subagents.StreamMsg{Kind: subagents.StreamThinking, Text: d})
	}
}

func (s *state) messageEnd(ev *event, send func(subagents.StreamMsg)) {
	m := ev.Message
	if m == nil || m.Role != "assistant" {
		return
	}
	if !s.msgDeltas { // some providers send the text only on message_end
		if t := string(m.Content); t != "" {
			s.sep()
			s.text.WriteString(t)
			send(subagents.StreamMsg{Kind: subagents.StreamText, Text: t})
		}
	}
	s.msgDeltas, s.sawAssistant = false, true
	s.stop, s.errMsg = m.StopReason, m.ErrorMessage
	s.spend(m.Usage, send)
}

// spend adds one model request's usage to the run and reports it.
func (s *state) spend(p piUsage, send func(subagents.StreamMsg)) {
	u := meter.Usage{InputTokens: p.Input, OutputTokens: p.Output, CacheReadTokens: p.CacheRead,
		CacheWriteTokens: p.CacheWrite, ReasoningTokens: p.Reasoning, Requests: 1}
	s.usage = s.usage.Add(u)
	send(subagents.StreamMsg{Kind: subagents.StreamUsage, Usage: &u})
}

// sep separates one assistant message's text from the previous message's.
func (s *state) sep() {
	if s.text.Len() > 0 {
		s.text.WriteString("\n\n")
	}
}

const (
	piDeltaFlushWindow = 40 * time.Millisecond
	piDeltaFlushBytes  = 512
)

// deltaCoalescer merges consecutive StreamText or StreamThinking deltas before sending onto the session channel,
// flushing immediately before any non-delta event or when the flush window/size threshold is reached.
type deltaCoalescer struct {
	emit func(subagents.StreamMsg)
	buf  subagents.StreamMsg
	text strings.Builder
	at   time.Time
}

func (c *deltaCoalescer) push(m subagents.StreamMsg) {
	if m.Kind != subagents.StreamText && m.Kind != subagents.StreamThinking {
		c.flush()
		c.emit(m)
		return
	}
	if c.buf.Kind != "" && c.buf.Kind != m.Kind {
		c.flush()
	}
	if c.buf.Kind == "" {
		c.buf = subagents.StreamMsg{Kind: m.Kind, Timestamp: m.Timestamp, SessionID: m.SessionID}
		c.at = m.Timestamp
	}
	c.text.WriteString(m.Text)
	if c.text.Len() >= piDeltaFlushBytes || m.Timestamp.Sub(c.at) >= piDeltaFlushWindow {
		c.flush()
	}
}

func (c *deltaCoalescer) flush() {
	if c.buf.Kind == "" {
		return
	}
	c.buf.Text = c.text.String()
	msg := c.buf
	c.buf = subagents.StreamMsg{}
	c.text.Reset()
	c.emit(msg)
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
	case has("context length", "context window", "too long", "maximum context"):
		return status.ErrContext
	case has("401", "403", "unauthorized", "forbidden", "api key"):
		return status.ErrAuth
	case has("429", "rate limit", "rate_limit", "too many requests", "resource_exhausted"):
		return status.ErrRateLimit
	case has("quota", "insufficient", "billing"):
		return status.ErrQuota
	case has("timeout", "timed out", "500", "502", "503", "504", "529", "overloaded", "connection", "econn", "reset by peer", "broken pipe", "eof"):
		return status.ErrTransient
	}
	return status.ErrFatal
}
