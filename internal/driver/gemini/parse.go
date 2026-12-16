package gemini

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// agyErrorPrefix marks agy's one structured failure line on stderr: {"short_error","retryable","error_id"}.
const agyErrorPrefix = "AGY_ERROR: "

type agyUsage struct {
	InputTokens     int64 `json:"input_tokens"`
	OutputTokens    int64 `json:"output_tokens"`
	ThinkingTokens  int64 `json:"thinking_tokens"`
	CacheReadTokens int64 `json:"cache_read_tokens"`
}

// toMeter folds thinking into output because meter.Usage counts reasoning as a share of output.
func (u agyUsage) toMeter() meter.Usage {
	return meter.Usage{
		InputTokens:     u.InputTokens,
		OutputTokens:    u.OutputTokens + u.ThinkingTokens,
		CacheReadTokens: u.CacheReadTokens,
		ReasoningTokens: u.ThinkingTokens,
	}
}

// agyEvent is one agy stream line; result.structured_output is the --json-schema object, absent without that flag.
type agyEvent struct {
	Event          string `json:"event"`
	ConversationID string `json:"conversation_id"`
	StepUpdate     struct {
		StepType  string          `json:"step_type"`
		State     string          `json:"state"`
		TextDelta string          `json:"text_delta"`
		Thinking  string          `json:"thinking"`
		ToolName  string          `json:"tool_name"`
		Usage     *agyUsage       `json:"usage"`
		Error     json.RawMessage `json:"error"`
	} `json:"step_update"`
	Result struct {
		ConversationID   string          `json:"conversation_id"`
		Status           string          `json:"status"`
		Response         string          `json:"response"`
		Error            string          `json:"error"`
		Usage            *agyUsage       `json:"usage"`
		StructuredOutput json.RawMessage `json:"structured_output"`
	} `json:"result"`
}

// agyError is agy's error object; status is an RPC code (DEADLINE_EXCEEDED) and reason a cause (print_timeout).
type agyError struct {
	ShortError string `json:"short_error"`
	Retryable  bool   `json:"retryable"`
	Status     string `json:"status"`
	Reason     string `json:"reason"`
}

// Parser turns agy stdout and stderr lines into normalized events and one outcome; it is not safe for concurrent use.
type Parser struct {
	sessionID    string
	trajectoryID string
	text         strings.Builder
	streamed     strings.Builder
	usage        meter.Usage
	toolOpen     bool
	sawResult    bool
	resultOK     bool
	response     string
	errText      string
	errKind      status.ErrorKind
	permDenied   string
	abandonedBg  bool
	stderrTail   []string
}

// NewParser returns an empty parser for one agy turn.
func NewParser() *Parser { return &Parser{} }

// Stdout parses one stream-json line; a line that is not JSON is kept as text so no output is lost.
func (p *Parser) Stdout(line []byte, now time.Time) []subagents.StreamMsg {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return nil
	}
	var ev agyEvent
	if err := json.Unmarshal(line, &ev); err != nil {
		p.streamed.Write(line)
		p.streamed.WriteByte('\n')
		return []subagents.StreamMsg{{Timestamp: now, Kind: subagents.StreamText, Text: string(line), Raw: line}}
	}
	var out []subagents.StreamMsg
	switch ev.Event {
	case "init":
		p.sessionID = ev.ConversationID
		out = append(out, subagents.StreamMsg{Kind: subagents.StreamStatus, Text: "init", SessionID: p.sessionID})
	case "step_update":
		out = p.step(ev)
	case "result":
		out = p.result(ev)
	default:
		out = append(out, subagents.StreamMsg{Kind: subagents.StreamStatus, Text: ev.Event})
	}
	for i := range out {
		out[i].Timestamp, out[i].Raw = now, line
	}
	return out
}

func (p *Parser) step(ev agyEvent) []subagents.StreamMsg {
	u := ev.StepUpdate
	var out []subagents.StreamMsg
	if u.Thinking != "" {
		p.streamed.WriteString(u.Thinking)
		out = append(out, subagents.StreamMsg{Kind: subagents.StreamThinking, Text: u.Thinking})
	}
	if u.StepType == "tool" {
		out = append(out, p.tool(u.ToolName, u.State)...)
	}
	if u.StepType == "error_message" && len(u.Error) > 0 {
		if p.noteError(rawErrorText(u.Error), false) {
			out = append(out, subagents.StreamMsg{Kind: subagents.StreamError, Text: p.errText})
		}
	}
	if u.StepType == "agent_response" {
		out = append(out, p.modelStep(u.TextDelta, u.Usage)...)
	}
	if u.Usage != nil {
		usage := u.Usage.toMeter()
		usage.Requests = 1
		p.usage = p.usage.Add(usage)
		out = append(out, subagents.StreamMsg{Kind: subagents.StreamUsage, Usage: &usage})
	}
	if len(out) == 0 {
		out = append(out, subagents.StreamMsg{Kind: subagents.StreamStatus, Text: u.StepType + " " + strings.ToLower(u.State)})
	}
	return out
}

// modelStep treats a model step with no text, or one reporting thinking tokens, as thinking so no watchdog stalls.
func (p *Parser) modelStep(delta string, usage *agyUsage) []subagents.StreamMsg {
	if delta != "" {
		p.text.WriteString(delta)
		p.streamed.WriteString(delta)
		return []subagents.StreamMsg{{Kind: subagents.StreamText, Text: delta}}
	}
	if usage == nil || usage.ThinkingTokens > 0 {
		return []subagents.StreamMsg{{Kind: subagents.StreamThinking}}
	}
	return nil
}

// tool emits one tool_use when a tool step opens and one tool_result when it ends, not one per update.
func (p *Parser) tool(name, state string) []subagents.StreamMsg {
	ended := state == "DONE" || state == "ERROR"
	wasOpen := p.toolOpen
	p.toolOpen = !ended
	var out []subagents.StreamMsg
	if !wasOpen {
		out = append(out, subagents.StreamMsg{Kind: subagents.StreamToolUse, ToolName: name})
	}
	if ended {
		out = append(out, subagents.StreamMsg{Kind: subagents.StreamToolResult, ToolName: name, Text: strings.ToLower(state)})
	}
	return out
}

func (p *Parser) result(ev agyEvent) []subagents.StreamMsg {
	r := ev.Result
	p.sawResult, p.response = true, r.Response
	if out := bytes.TrimSpace(r.StructuredOutput); len(out) > 0 && !bytes.Equal(out, []byte("null")) {
		p.response = string(out)
	}
	p.resultOK = r.Status == "SUCCESS"
	if r.ConversationID != "" {
		p.sessionID = r.ConversationID
	}
	var out []subagents.StreamMsg
	if r.Usage != nil {
		total := r.Usage.toMeter()
		total.Requests = max(1, p.usage.Requests)
		if rest := total.Sub(p.usage); !rest.IsZero() {
			out = append(out, subagents.StreamMsg{Kind: subagents.StreamUsage, Usage: &rest})
		}
		p.usage = total
	}
	if !p.resultOK {
		if p.noteError(cmp.Or(r.Error, r.Status), false, r.Status) {
			out = append(out, subagents.StreamMsg{Kind: subagents.StreamError, Text: p.errText})
		}
	}
	return append(out, subagents.StreamMsg{Kind: subagents.StreamDone, Text: strings.ToLower(r.Status), SessionID: p.sessionID})
}

// Stderr parses one stderr line; agy's AGY_ERROR JSON wins over any plain error line.
func (p *Parser) Stderr(line []byte, now time.Time) []subagents.StreamMsg {
	s := strings.TrimSpace(string(line))
	if s == "" {
		return nil
	}
	p.stderrTail = append(p.stderrTail, s)
	if len(p.stderrTail) > 64 {
		p.stderrTail = p.stderrTail[1:]
	}
	if id, ok := parseTrajectoryID(s); ok {
		p.trajectoryID = id
		return nil
	}
	if rest, ok := strings.CutPrefix(s, agyErrorPrefix); ok {
		var e agyError
		if err := json.Unmarshal([]byte(rest), &e); err == nil && e.ShortError != "" {
			if p.noteError(e.ShortError, e.Retryable, e.Status, e.Reason) {
				return []subagents.StreamMsg{{Timestamp: now, Kind: subagents.StreamError, Text: p.errText, Raw: line}}
			}
		}
		return nil
	}
	if tool, ok := parseHeadlessDenied(s); ok {
		p.permDenied = tool
		msg := fmt.Sprintf("headless auto-denied tool permission %q", tool)
		if p.noteError(msg, false) {
			return []subagents.StreamMsg{{Timestamp: now, Kind: subagents.StreamError, Text: p.errText, Raw: line}}
		}
	}
	if rest, ok := parseStderrErrorPrefix(s); ok {
		if p.noteError(rest, false) {
			return []subagents.StreamMsg{{Timestamp: now, Kind: subagents.StreamError, Text: p.errText, Raw: line}}
		}
	}
	if abandonedBgRe.MatchString(s) {
		p.abandonedBg = true
	}
	return nil
}

var (
	headlessDeniedRe = regexp.MustCompile(`(?i)required the "([^"]+)" permission that headless\s+mode cannot prompt for|soft-denying tool confirmation "([^"]+)"`)
	abandonedBgRe    = regexp.MustCompile(`(?i)terminating\s+\d+\s+background task\(s\) on exit`)
)

func parseHeadlessDenied(s string) (string, bool) {
	m := headlessDeniedRe.FindStringSubmatch(s)
	if m == nil {
		return "", false
	}
	tool := cmp.Or(m[1], m[2])
	return tool, tool != ""
}

func parseTrajectoryID(s string) (string, bool) {
	if len(s) < len("trajectory id:") || !strings.EqualFold(s[:len("trajectory id:")], "trajectory id:") {
		return "", false
	}
	id := strings.TrimSpace(s[len("trajectory id:"):])
	return id, id != ""
}

func parseStderrErrorPrefix(s string) (string, bool) {
	for _, prefix := range []string{"error: ", "[error] "} {
		if len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
			rest := strings.TrimSpace(s[len(prefix):])
			return rest, rest != ""
		}
	}
	return "", false
}

// noteError joins distinct errors and reports whether new error text was added.
func (p *Parser) noteError(text string, retryable bool, codes ...string) bool {
	text = strings.TrimSpace(text)
	if text == "" || strings.Contains(p.errText, text) {
		return false
	}
	if p.trajectoryID != "" && !strings.Contains(p.errText, p.trajectoryID) && !strings.Contains(text, p.trajectoryID) {
		text = "[trajectory " + p.trajectoryID + "] " + text
	}
	kind := Classify(strings.Join(append([]string{text}, codes...), " "), retryable)
	p.errText = joinText(p.errText, text)
	if p.errKind == "" || (genericKind(p.errKind) && !genericKind(kind)) {
		p.errKind = kind
	}
	return true
}

func genericKind(k status.ErrorKind) bool { return k == status.ErrTimeout || k == status.ErrFatal }

func rawErrorText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var obj struct {
		Message    string `json:"message"`
		ShortError string `json:"short_error"`
	}
	if json.Unmarshal(raw, &obj) == nil && (obj.ShortError != "" || obj.Message != "") {
		if obj.ShortError != "" {
			return obj.ShortError
		}
		return obj.Message
	}
	return string(raw)
}

// SessionID is agy's conversation id, from the init or result event.
func (p *Parser) SessionID() string { return p.sessionID }

// Streamed is every text and thinking byte seen so far, in stream order.
func (p *Parser) Streamed() string { return p.streamed.String() }

// Failure reports the classified failure seen so far; kind is "" when the stream carried none.
func (p *Parser) Failure() (status.ErrorKind, string) { return p.errKind, p.errText }

// Outcome is the completion a finished child earns from its stream alone; exit is the child's exit code.
func (p *Parser) Outcome(exit int) subagents.Completion {
	c := subagents.Completion{Usage: p.usage}
	c.Evidence.SetTerminal(p.sawResult)
	if p.sawResult && p.resultOK && exit == 0 && p.permDenied == "" {
		ans := cmp.Or(p.response, p.text.String())
		if !p.abandonedBg || strings.TrimSpace(ans) != "" {
			c.Status, c.Answer = status.DispatchOK, ans
			return c
		}
		p.noteError("agy terminated background task(s) on exit without a response", true)
	}
	c.Status, c.PartialOutput = status.DispatchFailed, p.Streamed()
	c.ErrorKind, c.Error = p.errKind, p.errText
	switch {
	case c.ErrorKind != "":
	case exit != 0:
		c.ErrorKind, c.Error = status.ErrTransient, fmt.Sprintf("agy exited %d: %s", exit, p.tail())
	default:
		c.ErrorKind, c.Error = status.ErrTransient, "agy exited without a result event"
	}
	return c
}

func (p *Parser) tail() string {
	if len(p.stderrTail) == 0 {
		return "no stderr"
	}
	var summary []string
	for _, s := range p.stderrTail {
		low := strings.ToLower(s)
		if strings.HasPrefix(low, "trajectory id:") || strings.HasPrefix(low, "error:") || strings.HasPrefix(low, "panic:") {
			summary = append(summary, s)
		}
	}
	if len(summary) > 0 {
		return strings.Join(summary, "; ")
	}
	for _, v := range slices.Backward(p.stderrTail) {
		if !isStackLine(v) {
			return v
		}
	}
	return p.stderrTail[len(p.stderrTail)-1]
}

func isStackLine(s string) bool {
	for _, prefix := range []string{
		"|", "-- stack trace:", "(1) attached stack trace", "Error types:", "Wraps:",
		"google3/", "third_party/", "runtime.",
	} {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

var httpCode = regexp.MustCompile(`(?i)\b(?:code|http)[ :]+([1-5][0-9]{2})\b`)

// classRule matches a failure by HTTP code range or wording; the first matching rule in classRules wins.
type classRule struct {
	kind     status.ErrorKind
	codes    []int
	minCode  int
	words    []string
	needBoth bool
}

// classRules follow the proxy's upstream table: auth, quota and rate limit stay distinct, 5xx is transient.
var classRules = []classRule{
	{kind: status.ErrAuth, codes: []int{http.StatusUnauthorized, http.StatusForbidden}, words: []string{
		"unauthenticated", "unauthorized", "permission_denied", "invalid token", "invalid_grant", "not logged in",
		"please log in", "login required"}},
	{kind: status.ErrQuota, codes: []int{http.StatusPaymentRequired}, words: []string{
		"quota", "resource_exhausted", "exhausted", "insufficient credit"}},
	{kind: status.ErrRateLimit, codes: []int{http.StatusTooManyRequests}, words: []string{
		"rate limit", "rate_limit", "too many requests"}},
	{kind: status.ErrTransient, minCode: http.StatusInternalServerError, words: []string{
		"unavailable", "transport error", "connection reset", "connection refused"}},
	{kind: status.ErrTimeout, words: []string{"timeout", "deadline_exceeded"}},
	{kind: status.ErrContext, codes: []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge}, needBoth: true,
		words: []string{"context length", "context window", "too long", "maximum context", "too many tokens"}},
	{kind: status.ErrUsage, minCode: http.StatusBadRequest, words: []string{
		"invalid model selection", "--effort is not supported", "flags provided but not defined", "unknown flag"}},
}

func (r classRule) match(code int, low string) bool {
	codeHit := slices.Contains(r.codes, code) || (r.minCode > 0 && code >= r.minCode)
	wordHit := slices.ContainsFunc(r.words, func(w string) bool { return strings.Contains(low, w) })
	if r.needBoth {
		return codeHit && wordHit
	}
	return codeHit || wordHit
}

// Classify maps an agy failure text to an error kind; unmatched text is transient when agy says retryable, else fatal.
func Classify(text string, retryable bool) status.ErrorKind {
	low := strings.ToLower(text)
	code := 0
	if m := httpCode.FindStringSubmatch(text); m != nil {
		code, _ = strconv.Atoi(m[1])
	}
	for _, r := range classRules {
		if r.match(code, low) {
			return r.kind
		}
	}
	if retryable {
		return status.ErrTransient
	}
	return status.ErrFatal
}
