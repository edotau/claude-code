package pi

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent/retry"
	"github.com/edotau/claude-code/internal/agent/wire"
)

// piEvent is one line of `pi --mode json`; only the fields the parser and the driver read are decoded.
type piEvent struct {
	Type string `json:"type"`
	// session: the session id
	ID string `json:"id"`
	// agent_settled: the run was cancelled
	Aborted    bool            `json:"aborted"`
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	Args       json.RawMessage `json:"args"`
	Result     json.RawMessage `json:"result"`
	IsError    bool            `json:"isError"`
	// message_update: the in-flight message's cumulative usage; tool_execution_end: how long the tool ran
	Usage      json.RawMessage `json:"usage"` // decoded leniently: a malformed one never aborts the stream
	DurationMs json.RawMessage `json:"durationMs"`
	// auto_retry_start
	Attempt      looseInt `json:"attempt"`
	MaxAttempts  looseInt `json:"maxAttempts"`
	DelayMs      looseInt `json:"delayMs"`
	ErrorMessage string   `json:"errorMessage"`
	// compaction_start: why; auto_retry_end: whether the retries won and the last error
	Reason     string `json:"reason"`
	Success    *bool  `json:"success"`
	FinalError string `json:"finalError"`
	// rpc response frames
	Command string `json:"command"`
	Error   string `json:"error"`
	Data    *struct {
		Disposition string `json:"disposition"`
	} `json:"data"`
	Message *struct {
		Role          string          `json:"role"`
		Model         string          `json:"model"`
		ResponseModel string          `json:"responseModel"`
		StopReason    string          `json:"stopReason"`
		ErrorMessage  string          `json:"errorMessage"`
		Usage         piUsage         `json:"usage"`
		Content       json.RawMessage `json:"content"`
		ToolName      string          `json:"toolName"`
		ToolCallID    string          `json:"toolCallId"`
		Diagnostics   []piDiagnostic  `json:"diagnostics"`
		NestedCalls   *piNestedCalls  `json:"nestedCalls"`
	} `json:"message"`
	Update *struct {
		Type    string          `json:"type"`
		Delta   json.RawMessage `json:"delta"`
		Content json.RawMessage `json:"content"` // thinking_end: the whole block
	} `json:"assistantMessageEvent"`
}

// looseInt is a retry notice's number: a fraction is truncated and an off-type value reads 0, never a decode error.
type looseInt int

func (n *looseInt) UnmarshalJSON(b []byte) error {
	var f float64
	_ = json.Unmarshal(b, &f)
	*n = looseInt(f)
	return nil
}

// piDiagnostic is a provider/runtime warning carried on an assistant message.
type piDiagnostic struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// piNestedCalls records bounded tool calls a tool (such as codemode) executed internally.
type piNestedCalls struct {
	Calls    []piNestedCall `json:"calls"`
	Complete bool           `json:"complete"`
}

type piNestedCall struct {
	ID         string          `json:"id"`
	Name       string          `json:"name"`
	Arguments  json.RawMessage `json:"arguments"`
	Status     string          `json:"status"`
	DurationMs int64           `json:"durationMs"`
	Error      string          `json:"error"`
}

// piUsage is an assistant message_end usage; output already counts reasoning and cacheWrite counts cacheWrite1h.
type piUsage struct {
	Input, Output, CacheRead, CacheWrite, CacheWrite1h, Reasoning int
	Cost                                                          struct{ Total float64 }
}

// durationMs is the tool's run time, 0 when absent or malformed.
func (ev piEvent) durationMs() int64 {
	var d int64
	_ = json.Unmarshal(ev.DurationMs, &d)
	return max(d, 0)
}

// compactedLine is "compacted 150000→32000" from compaction_end's result, bare "compacted" without both numbers.
func (ev piEvent) compactedLine() string {
	var r struct{ TokensBefore, EstimatedTokensAfter int }
	if json.Unmarshal(ev.Result, &r) != nil || r.TokensBefore <= 0 || r.EstimatedTokensAfter <= 0 {
		return "compacted"
	}
	return fmt.Sprintf("compacted %d→%d", r.TokensBefore, r.EstimatedTokensAfter)
}

func (u piUsage) zero() bool {
	return u.Input+u.Output+u.CacheRead+u.CacheWrite == 0
}

// usageEvery is the least gap between two live usage events; it matches the record's activity save interval.
var usageEvery = 2 * time.Second

// parseEvents turns Pi's JSONL into wire events; the exit code says nothing, so the stream alone decides failure.
func parseEvents(br *bufio.Reader, sink wire.Sink, onMeaningful func(), onEvent func(piEvent) error, logs ...wire.StreamLog) (wire.Result, error) {
	return parseEventsMode(br, sink, onMeaningful, onEvent, false, logs...)
}

// parseEventsMode decodes Pi JSONL events; stopOnSettled returns right after agent_settled (for --mode rpc turns).
func parseEventsMode(br *bufio.Reader, sink wire.Sink, onMeaningful func(), onEvent func(piEvent) error, stopOnSettled bool, logs ...wire.StreamLog) (res wire.Result, _ error) {
	t := &piTurn{open: map[string]string{}, sink: sink, lg: wire.PickLog(logs), res: &res,
		onMeaningful: onMeaningful, onEvent: onEvent, stopOnSettled: stopOnSettled}
	defer t.flushLog()
	tr, err := wire.DecodeEvents(br, t.lg, "decode pi json", true, nil, t.handle)
	res.Transport = tr
	if err == nil {
		err = t.finish(false)
	}
	res.Answer = t.text()
	if h := res.Handback; h != nil && err == nil { // an errored run keeps the typed field but gets no footer
		res.Answer = strings.TrimSpace(res.Answer + "\n\n" + h.Footer())
		err = sink.Emit(wire.Event{Type: wire.EventText, Text: h.Footer(), Sep: true})
	}
	return res, err
}

// parseHandback decodes a call's args after repair; the error is the problem a call that fails the schema has.
func parseHandback(args json.RawMessage) (wire.Handback, error) {
	h, _, err := wire.DecodeHandback(string(args)) // the same check the guard applies
	return h, err
}

// piTurn is parseEvents' state across one run's events.
type piTurn struct {
	sink          wire.Sink
	lg            wire.StreamLog
	res           *wire.Result
	answer        []string // one entry per assistant message that spoke
	cur           strings.Builder
	blockDelta    bool // text_delta arrived in the current text block; suppresses duplicate text_end
	logLine       strings.Builder
	think         strings.Builder // thinking deltas since the last thinking_end
	stop          string          // the last assistant message's stop reason; only the last one decides the run
	errMsg        string          // and its error message
	assistant     bool
	open          map[string]string        // running tool calls, id to write path
	calls         map[string]wire.Handback // handback calls awaiting their result, by tool call id
	inflight      piUsage                  // the last non-zero usage of the message still streaming; zero mid-turn means unknown
	usageAt       time.Time
	progressed    bool
	finished      bool
	aborted       bool
	fired         bool
	onMeaningful  func()
	onEvent       func(piEvent) error
	stopOnSettled bool
}

func (t *piTurn) handle(ev piEvent, ts *wire.TransportTracker) (bool, error) {
	if t.onEvent != nil {
		if err := t.onEvent(ev); err != nil { // an error stops the stream before this event is forwarded
			return false, err
		}
	}
	if !t.fired && t.onMeaningful != nil && isMeaningful(ev) {
		t.fired = true
		t.onMeaningful()
	}
	if t.stopOnSettled && ev.Type == "response" {
		return handleRPCResponse(t, ev)
	}
	return stopRPCSettled(t.stopOnSettled, ev.Type, t.apply(ev, ts))
}

// handleRPCResponse handles Pi RPC command acknowledgments; rejected prompts end the turn at a clean boundary.
func handleRPCResponse(t *piTurn, ev piEvent) (bool, error) {
	if ev.Command != "prompt" {
		return false, nil
	}
	if ev.Success != nil && !*ev.Success {
		return true, wire.NewResultError(retry.Fatal("pi", errors.New(cmp.Or(ev.Error, "pi rpc prompt rejected"))))
	}
	if ev.Data != nil && ev.Data.Disposition == "handled" {
		t.finished = true
		return true, nil
	}
	return false, nil
}

// stopRPCSettled stops an RPC turn right after agent_settled, marking turn errors as boundary-safe ResultErrors.
func stopRPCSettled(stopOnSettled bool, typ string, err error) (bool, error) {
	if !stopOnSettled || typ != "agent_settled" {
		return false, err
	}
	if err != nil {
		err = wire.NewResultError(err) // agent_settled was consumed: the stream sits at a clean turn boundary
	}
	return true, err
}

// isMeaningful reports real model output; lifecycle and empty deltas only renew the idle timeout.
func isMeaningful(ev piEvent) bool {
	switch ev.Type {
	case "tool_execution_start":
		return true
	case "message_update":
		if ev.Update == nil {
			return false
		}
		d, err := deltaText(ev.Update.Delta)
		return err == nil && strings.TrimSpace(d) != ""
	case "message_end":
		return ev.Message != nil && ev.Message.Role == "assistant" && ev.Message.Usage.Output > 0
	}
	return false
}

func (t *piTurn) apply(ev piEvent, ts *wire.TransportTracker) error {
	switch ev.Type {
	case "agent_start", "turn_start", "message_start", "message_update", "message_end", "tool_execution_start", "auto_retry_start":
		t.finished = false // work after agent_settled voids that judgment; only a later agent_settled settles the run
	}
	switch ev.Type {
	case "session":
		t.res.SessionID = ev.ID
		return t.sink.Emit(wire.Event{Type: wire.EventStart, SessionID: ev.ID})
	case "message_update":
		return t.update(ev)
	case "tool_execution_start":
		t.flushLog()
		t.lg.Emit("tool", ev.ToolName)
		t.progressed = true
		t.open[ev.ToolCallID] = ev.writePath()
		t.noteHandback(ev)
		use := wire.ToolEvent(ev.ToolName, ev.ToolCallID)
		use.Text = ev.argSummary()
		if sofar := t.sofar(); sofar != (wire.Usage{}) {
			use.Usage = &sofar
		}
		return t.sink.Emit(use)
	case "tool_execution_end":
		return t.toolEnd(ev)
	case "auto_retry_start", "summarization_retry_scheduled", "compaction_start", "compaction_end", "auto_retry_end":
		return t.phase(ev, ts)
	case "message_end":
		return t.messageEnd(ev)
	case "agent_settled":
		// agent_end is not final: overflow compaction and retries continue after it; agent_settled ends the run
		t.aborted = ev.Aborted
		return t.finish(true)
	}
	return nil
}

func (t *piTurn) phase(ev piEvent, ts *wire.TransportTracker) error {
	t.flushLog()
	switch ev.Type {
	case "auto_retry_start", "summarization_retry_scheduled":
		ts.Retry(nil)
		return t.retry(ev)
	}
	out := phaseEvent(ev)
	t.lg.Emit("phase", out.Status+": "+out.Text)
	return t.sink.Emit(out)
}

func (t *piTurn) retry(ev piEvent) error {
	text := fmt.Sprintf("attempt %d/%d retry_in=%dms", ev.Attempt, ev.MaxAttempts, ev.DelayMs)
	t.lg.Emit("retry", text)
	return t.sink.Emit(wire.Event{Type: wire.EventRetry, Text: text})
}

// phaseEvent marks a compaction or a retry sequence starting, ending well ("running") or ending badly ("warning").
func phaseEvent(ev piEvent) wire.Event {
	out := wire.Event{Type: wire.EventProgress, Agent: "pi", Status: "running"}
	switch ev.Type {
	case "compaction_start":
		out.Status, out.Text = "compacting", ev.Reason
	case "compaction_end":
		out.Text = ev.compactedLine()
		if ev.Aborted {
			out.Status, out.Text = "warning", "compaction aborted"
		} else if ev.ErrorMessage != "" {
			out.Status, out.Text = "warning", ev.ErrorMessage
		}
	case "auto_retry_end":
		if ev.Success != nil && !*ev.Success || ev.FinalError != "" {
			out.Status, out.Text = "warning", cmp.Or(ev.FinalError, "retries failed")
		}
	}
	return out
}

// noteHandback keeps a well-formed handback call until its result says it ran.
func (t *piTurn) noteHandback(ev piEvent) {
	if ev.ToolName != "handback" {
		t.res.Handback = nil // a later tool voids an earlier finished handback, leaving parallel in-flight calls intact
		return
	}
	h, err := parseHandback(ev.Args)
	if err != nil {
		return // an invalid call is no verdict: the answer text goes through the schema repair
	}
	if t.calls == nil {
		t.calls = map[string]wire.Handback{}
	}
	t.calls[ev.ToolCallID] = h
}

func (t *piTurn) toolEnd(ev piEvent) error {
	t.flushLog()
	path := cmp.Or(t.open[ev.ToolCallID], ev.writePath())
	delete(t.open, ev.ToolCallID)
	status := "completed"
	if ev.IsError {
		status = "error"
	} else if path != "" {
		t.res.Written = append(t.res.Written, path)
	}
	if h, ok := t.calls[ev.ToolCallID]; ok {
		delete(t.calls, ev.ToolCallID)
		if !ev.IsError {
			t.res.Handback = &h // the last successful call wins; the guard makes it final
		}
	}
	t.lg.Emit("tool", ev.ToolName+": "+status)
	return t.sink.Emit(wire.Event{Type: wire.EventToolResult, Tool: &wire.ToolRef{Name: ev.ToolName, ID: ev.ToolCallID},
		Status: status, Text: ev.resultLine(), DurationMs: ev.durationMs()})
}

func (t *piTurn) update(ev piEvent) error {
	if err := t.delta(ev); err != nil {
		return err
	}
	var u piUsage
	if json.Unmarshal(ev.Usage, &u) != nil {
		return nil
	}
	return t.liveUsage(u)
}

// sofar is the run's usage through the last message_end plus the message still streaming.
func (t *piTurn) sofar() wire.Usage {
	return addUsage(t.res.Usage, t.inflight)
}

func addUsage(u wire.Usage, tu piUsage) wire.Usage {
	u.InputTokens += tu.Input
	u.CacheReadTokens += tu.CacheRead
	u.CacheCreationTokens += tu.CacheWrite
	u.OutputTokens += tu.Output
	u.CostUSD += tu.Cost.Total
	return u
}

// liveUsage keeps the streaming message's latest non-zero cumulative usage; it forwards one at most per usageEvery.
func (t *piTurn) liveUsage(u piUsage) error {
	if u.zero() {
		return nil
	}
	t.inflight = u
	if now := time.Now(); now.Sub(t.usageAt) >= usageEvery {
		t.usageAt = now
		sofar := t.sofar()
		return t.sink.Emit(wire.Event{Type: wire.EventUsage, Usage: &sofar})
	}
	return nil
}

// argSummary is the tool call's primary argument (command, pattern or path), else its compact args, on one line.
func (ev piEvent) argSummary() string {
	var a map[string]any
	if json.Unmarshal(ev.Args, &a) != nil {
		return ""
	}
	for _, k := range []string{"command", "pattern", "path", "file_path", "query", "url"} {
		if v, ok := a[k].(string); ok && v != "" {
			return wire.Summary(v)
		}
	}
	if len(a) == 0 {
		return ""
	}
	return wire.Summary(string(ev.Args))
}

// resultLine is the first line of the tool result's text; a failed call's text is its error.
func (ev piEvent) resultLine() string {
	var r struct {
		Content []struct{ Text string }
	}
	if json.Unmarshal(ev.Result, &r) != nil {
		var s string
		_ = json.Unmarshal(ev.Result, &s)
		return wire.FirstLine(s)
	}
	for _, c := range r.Content {
		if line := wire.FirstLine(c.Text); line != "" {
			return line
		}
	}
	return ""
}

func (ev piEvent) writePath() string {
	if ev.ToolName != "write" && ev.ToolName != "edit" || len(ev.Args) == 0 {
		return ""
	}
	var a struct {
		Path string `json:"path"`
	}
	_ = json.Unmarshal(ev.Args, &a)
	return strings.TrimPrefix(a.Path, "@")
}

// deltaText is a delta's text: a string, or the text parts of a content array (qwen sends one); else an error.
func deltaText(raw json.RawMessage) (string, error) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil
	}
	var parts []struct{ Text string }
	if err := json.Unmarshal(raw, &parts); err != nil {
		return "", err
	}
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(p.Text)
	}
	return b.String(), nil
}

// delta streams assistant text; a later message's first chunk starts a new turn.
func (t *piTurn) delta(ev piEvent) error {
	u := ev.Update
	if u == nil {
		return nil
	}
	if strings.HasPrefix(u.Type, "thinking_") {
		return t.thinking(u.Type, u.Delta, u.Content)
	}
	switch u.Type {
	case "text_start":
		t.blockDelta = false
	case "text_delta":
		return emitPiDelta(t, u.Delta)
	case "text_end":
		return emitPiTextEnd(t, u.Content)
	}
	return nil
}

func emitPiDelta(t *piTurn, raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	d, err := deltaText(raw)
	if err != nil {
		return fmt.Errorf("decode pi text_delta: %w", err)
	}
	t.blockDelta = t.blockDelta || d != ""
	return emitPiText(t, d)
}

func emitPiTextEnd(t *piTurn, raw json.RawMessage) error {
	had := t.blockDelta
	t.blockDelta = false
	if had || len(raw) == 0 {
		return nil
	}
	d, err := deltaText(raw)
	if err != nil {
		return nil
	}
	return emitPiText(t, d)
}

// emitPiText appends assistant text to the active turn, logs it and forwards a wire text event.
func emitPiText(t *piTurn, d string) error {
	if d == "" {
		return nil
	}
	sep := t.cur.Len() == 0 && len(t.answer) > 0
	t.cur.WriteString(d)
	t.progressed = true
	t.logDelta(d)
	return t.sink.Emit(wire.Event{Type: wire.EventText, Text: d, Sep: sep})
}

// assistantContentText extracts text blocks from a message_end content payload when no deltas streamed.
func assistantContentText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct{ Type, Text string }
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		if (p.Type == "" || p.Type == "text") && p.Text != "" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// thinking gathers a reasoning block's deltas and emits it as one summary line at thinking_end.
func (t *piTurn) thinking(kind string, delta, content json.RawMessage) error {
	switch kind {
	case "thinking_delta":
		if d, err := deltaText(delta); err == nil {
			t.think.WriteString(d)
		}
	case "thinking_end":
		var whole string
		if json.Unmarshal(content, &whole) != nil || strings.TrimSpace(whole) == "" {
			whole = t.think.String()
		}
		t.think.Reset()
		if line := wire.Summary(whole); line != "" {
			return t.sink.Emit(wire.Event{Type: wire.EventThinking, Text: line})
		}
	}
	return nil
}

// logDelta keeps token boundaries out of the log without delaying foreground text events.
func (t *piTurn) logDelta(text string) {
	if t.lg == nil {
		return
	}
	for text != "" {
		line, rest, newline := strings.Cut(text, "\n")
		t.logLine.WriteString(line)
		if !newline {
			return
		}
		t.flushLog()
		text = rest
	}
}

func (t *piTurn) flushLog() {
	if t.logLine.Len() > 0 {
		t.lg.Emit("assistant", t.logLine.String())
		t.logLine.Reset()
	}
}

func (t *piTurn) messageEnd(ev piEvent) error {
	m := ev.Message
	if m == nil {
		return nil
	}
	if m.Role == "toolResult" {
		return t.toolResultMessageEnd(ev)
	}
	if m.Role != "assistant" {
		return nil
	}
	if t.cur.Len() == 0 && len(m.Content) > 0 {
		if err := emitPiText(t, assistantContentText(m.Content)); err != nil {
			return err
		}
	}
	t.res.Turns++
	t.flushLog()
	if text := strings.TrimSpace(t.cur.String()); text != "" {
		t.answer = append(t.answer, text)
	}
	t.cur.Reset()
	t.blockDelta = false
	t.res.Reported = cmp.Or(m.Model, m.ResponseModel, t.res.Reported)
	t.res.Usage = addUsage(t.res.Usage, m.Usage) // message_end's usage is the message's total: replaces inflight
	t.inflight = piUsage{}
	t.assistant, t.stop, t.errMsg = true, m.StopReason, m.ErrorMessage
	return t.emitDiagnostics(m.Diagnostics)
}

func (t *piTurn) emitDiagnostics(diags []piDiagnostic) error {
	for _, diag := range diags {
		if text := strings.TrimSpace(cmp.Or(diag.Message, diag.Code)); text != "" {
			t.lg.Emit("diagnostic", text)
			if err := t.sink.Emit(wire.Event{Type: wire.EventProgress, Agent: "pi", Status: "warning", Text: text}); err != nil {
				return err
			}
		}
	}
	return nil
}

// toolResultMessageEnd folds nested tool usage and codemode nestedCalls from a toolResult message_end.
func (t *piTurn) toolResultMessageEnd(ev piEvent) error {
	m := ev.Message
	if !m.Usage.zero() {
		t.res.Usage = addUsage(t.res.Usage, m.Usage)
		sofar := t.sofar()
		if err := t.sink.Emit(wire.Event{Type: wire.EventUsage, Usage: &sofar}); err != nil {
			return err
		}
	}
	if m.NestedCalls == nil {
		return nil
	}
	for _, c := range m.NestedCalls.Calls {
		status := "completed"
		if c.Status == "error" || c.Status == "unfinished" {
			status = "error"
		} else if p := (piEvent{ToolName: c.Name, Args: c.Arguments}).writePath(); p != "" {
			t.res.Written = append(t.res.Written, p)
		}
		label := cmp.Or(m.ToolName, "tool") + "/" + cmp.Or(c.Name, "call")
		text := cmp.Or(wire.FirstLine(c.Error), (piEvent{Args: c.Arguments}).argSummary())
		t.lg.Emit("nested", label+": "+status)
		if err := t.sink.Emit(wire.Event{
			Type: wire.EventToolResult, Tool: &wire.ToolRef{Name: label, ID: c.ID},
			Status: status, Text: text, DurationMs: max(c.DurationMs, 0),
		}); err != nil {
			return err
		}
	}
	return nil
}

// text is the answer so far, including a message that was cut off before its message_end.
func (t *piTurn) text() string {
	return strings.TrimSpace(strings.Join(append(slices.Clone(t.answer), t.cur.String()), "\n"))
}

// stopLength is pi-ai's stop reason for the output token limit.
const stopLength = "length"

// stopFailure accepts only pi-ai's stop reason "stop"; unknown reasons fail.
func stopFailure(reason, errMsg string) string {
	switch reason {
	case "stop":
		return ""
	case "error":
		return cmp.Or(errMsg, "pi request failed")
	case "aborted":
		return cmp.Or(errMsg, "pi request aborted")
	case stopLength:
		return "pi response truncated: the model reached its output token limit"
	case "toolUse":
		return "pi stopped with a tool call pending"
	case "deferred":
		return "pi response deferred: asynchronous retrieval not supported"
	}
	return fmt.Sprintf("pi ended on unfinished stop reason %q", reason)
}

// errNoAnswer is the failure of a run whose stream held no assistant message.
var errNoAnswer = errors.New("pi ended without an answer")

// failure is why the run did not finish well, or "" when the last message stopped cleanly and nothing is left open.
func (t *piTurn) failure() string {
	switch {
	case !t.assistant:
		return errNoAnswer.Error()
	case t.aborted:
		return "pi run aborted"
	case len(t.open) > 0:
		return "pi left a tool call running"
	}
	return stopFailure(t.stop, t.errMsg)
}

// finish settles the run once; without agent_settled (a cut-off stream) even a clean-looking run is an error.
func (t *piTurn) finish(settled bool) error {
	t.flushLog()
	if t.finished {
		return nil
	}
	t.finished = true
	msg := t.failure()
	if !settled && t.assistant {
		msg = "pi ended before finishing: " + cmp.Or(msg, "no final event")
	}
	if msg == "" {
		return nil
	}
	if err := wire.EmitError(t.lg, t.sink, msg); err != nil {
		return err
	}
	cause := errors.New(msg)
	if msg == errNoAnswer.Error() {
		cause = errNoAnswer
	}
	e := retry.Classify("pi", cause, t.progressed)
	if t.truncated() {
		e.Budget = retry.BudgetOutput // always a budget end, progress or not (A2)
	}
	return e
}

// truncated is a clean-looking run that stopped at the model's output token limit.
func (t *piTurn) truncated() bool {
	return t.assistant && !t.aborted && len(t.open) == 0 && t.stop == stopLength
}
