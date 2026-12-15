package copilot

import (
	"encoding/json"
	"strings"
	"time"

	sdk "github.com/github/copilot-sdk/go"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// creditNano converts the runtime's AI credits to the nano unit the limit hit records.
const creditNano = 1e9

// onEvent normalizes one SDK event; it runs on the SDK read loop and never blocks.
func (h *handle) onEvent(ev sdk.SessionEvent) {
	switch d := ev.Data.(type) {
	case *sdk.AssistantMessageDeltaData:
		h.delta(d.MessageID, d.DeltaContent)
	case *sdk.AssistantMessageData:
		h.message(d)
	case *sdk.AssistantReasoningDeltaData:
		h.reasoning(d.ReasoningID, d.DeltaContent, true)
	case *sdk.AssistantReasoningData:
		h.reasoning(d.ReasoningID, d.Content, false)
	case *sdk.ToolExecutionStartData:
		h.toolStart(d)
	case *sdk.ToolExecutionCompleteData:
		h.toolDone(d)
	default:
		h.onControl(ev)
	}
}

// onControl handles usage and the events that end the run.
func (h *handle) onControl(ev sdk.SessionEvent) {
	switch d := ev.Data.(type) {
	case *sdk.AssistantUsageData:
		h.addUsage(d)
	case *sdk.SessionErrorData:
		h.sessionError(d)
	case *sdk.SessionLimitsExhaustedRequestedData:
		h.limitsExhausted(d)
	case *sdk.SessionIdleData:
		h.idle(d)
	}
}

func (h *handle) delta(id, s string) {
	h.mu.Lock()
	h.streamed[id] = true
	h.pending.WriteString(s)
	h.mu.Unlock()
	h.emit(subagents.StreamMsg{Kind: subagents.StreamText, Text: s})
}

// message finishes one assistant message; text already streamed as deltas is not emitted twice.
func (h *handle) message(d *sdk.AssistantMessageData) {
	h.mu.Lock()
	seen := h.streamed[d.MessageID]
	h.pending.Reset()
	if d.Content != "" {
		h.msgs = append(h.msgs, d.Content)
	}
	h.mu.Unlock()
	if !seen && d.Content != "" {
		h.emit(subagents.StreamMsg{Kind: subagents.StreamText, Text: d.Content})
	}
}

func (h *handle) reasoning(id, s string, delta bool) {
	h.mu.Lock()
	if !delta && h.streamed[id] {
		h.mu.Unlock()
		return
	}
	if delta {
		h.streamed[id] = true
	}
	h.thinking.WriteString(s)
	h.mu.Unlock()
	h.emit(subagents.StreamMsg{Kind: subagents.StreamThinking, Text: s})
}

func (h *handle) toolStart(d *sdk.ToolExecutionStartData) {
	h.mu.Lock()
	h.toolNames[d.ToolCallID] = d.ToolName
	h.mu.Unlock()
	args, _ := json.Marshal(d.Arguments) // display text only; an unencodable argument shows as empty
	h.emit(subagents.StreamMsg{Kind: subagents.StreamToolUse, ToolName: d.ToolName, Text: string(args)})
}

func (h *handle) toolDone(d *sdk.ToolExecutionCompleteData) {
	h.mu.Lock()
	name := h.toolNames[d.ToolCallID]
	h.mu.Unlock()
	out := ""
	switch {
	case d.Result != nil:
		out = d.Result.Content
	case d.Error != nil:
		out = d.Error.Message
	}
	h.emit(subagents.StreamMsg{Kind: subagents.StreamToolResult, ToolName: name, Text: out})
}

// addUsage sums one model call; input counts are taken to include cache reads, so those are split out.
func (h *handle) addUsage(d *sdk.AssistantUsageData) {
	u := meter.Usage{Requests: 1}
	if d.CacheReadTokens != nil {
		u.CacheReadTokens = *d.CacheReadTokens
	}
	if d.CacheWriteTokens != nil {
		u.CacheWriteTokens = *d.CacheWriteTokens
	}
	if d.InputTokens != nil {
		u.InputTokens = max(*d.InputTokens-u.CacheReadTokens, 0)
	}
	if d.OutputTokens != nil {
		u.OutputTokens = *d.OutputTokens
	}
	if d.ReasoningTokens != nil {
		u.ReasoningTokens = *d.ReasoningTokens
	}
	h.mu.Lock()
	h.usage = h.usage.Add(u)
	h.mu.Unlock()
	h.emit(subagents.StreamMsg{Kind: subagents.StreamUsage, Usage: &u})
}

// sessionError ends the run; the SDK error type picks the dispatch error kind.
func (h *handle) sessionError(d *sdk.SessionErrorData) {
	kind := status.ErrFatal
	switch d.ErrorType {
	case "quota":
		kind = status.ErrQuota
	case "rate_limit":
		kind = status.ErrRateLimit
	case "authentication", "authorization":
		kind = status.ErrAuth
	case "context_limit":
		kind = status.ErrContext
	}
	h.emit(subagents.StreamMsg{Kind: subagents.StreamError, Text: d.Message})
	h.finish(status.DispatchFailed, kind, d.Message, nil)
}

// limitsExhausted maps the SDK's "session limits exhausted" request to a quota failure carrying the credit cap.
func (h *handle) limitsExhausted(d *sdk.SessionLimitsExhaustedRequestedData) {
	msg := "session AI credit limit exhausted"
	hit := &meter.LimitHit{
		Budget: meter.BudgetCost, Limit: int64(d.MaxAiCredits * creditNano),
		Observed: int64(d.UsedAiCredits * creditNano), Unit: "credits_nano", Reason: msg, At: time.Now(),
	}
	h.emit(subagents.StreamMsg{Kind: subagents.StreamError, Text: msg})
	h.finish(status.DispatchFailed, status.ErrQuota, msg, hit)
}

func (h *handle) idle(d *sdk.SessionIdleData) {
	if d.Aborted != nil && *d.Aborted {
		h.finish(status.DispatchCanceled, status.ErrCanceled, "turn aborted", nil)
		return
	}
	h.finish(status.DispatchOK, "", "", nil)
}

// emit never blocks the SDK read loop; a full buffer drops the stream message only.
func (h *handle) emit(m subagents.StreamMsg) {
	m.Timestamp = time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.finished {
		return
	}
	if h.session != nil {
		m.SessionID = h.session.SessionID
	}
	select {
	case h.events <- m:
	default:
	}
}

// finish records the terminal completion once, emits done and closes the stream.
func (h *handle) finish(st status.DispatchStatus, kind status.ErrorKind, msg string, hit *meter.LimitHit) {
	h.mu.Lock()
	if h.finished {
		h.mu.Unlock()
		return
	}
	h.finished = true
	h.comp = h.build(st, kind, msg, hit)
	sid := ""
	if h.session != nil {
		sid = h.session.SessionID
	}
	u := h.usage
	h.sendDone(subagents.StreamMsg{Timestamp: time.Now(), Kind: subagents.StreamDone, SessionID: sid, Usage: &u, Text: string(st)})
	close(h.events)
	close(h.done)
	h.mu.Unlock()
}

// sendDone drops the oldest message to make room so the terminal message always arrives.
func (h *handle) sendDone(m subagents.StreamMsg) {
	for {
		select {
		case h.events <- m:
			return
		default:
			select {
			case <-h.events:
			default:
			}
		}
	}
}

// build assembles the completion; partial output is kept for every non-ok end. Caller holds mu.
func (h *handle) build(st status.DispatchStatus, kind status.ErrorKind, msg string, hit *meter.LimitHit) subagents.Completion {
	c := subagents.Completion{
		Trace: h.spec.Trace, Status: st, ErrorKind: kind, Error: msg, Route: h.spec.Route,
		Budget: h.spec.Budget, Limit: hit, Usage: h.usage, Abilities: h.spec.Abilities, At: time.Now(),
	}
	switch {
	case st == status.DispatchOK && len(h.msgs) > 0:
		c.Answer = h.msgs[len(h.msgs)-1]
		if len(h.spec.OutputSchema) > 0 && h.spec.Route.Wire == route.WireResponses {
			c.Answer = textx.RelaxAnswer(h.spec.OutputSchema, c.Answer)
		}
	case st != status.DispatchOK:
		c.PartialOutput = h.partial()
	}
	return c
}

// partial is the text already produced, falling back to reasoning when no text arrived.
func (h *handle) partial() string {
	text := strings.Join(h.msgs, "\n") + h.pending.String()
	if text != "" {
		return text
	}
	return h.thinking.String()
}

// snapshot returns the completion, or a running partial before the end.
func (h *handle) snapshot() subagents.Completion {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.finished {
		return h.comp
	}
	return h.build(status.DispatchRunning, "", "", nil)
}
