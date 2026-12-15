package opencode

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// eventBuffer lets a reader run ahead of a slow consumer without blocking on every delta.
const (
	eventBuffer      = 256
	deltaFlushWindow = 40 * time.Millisecond
	deltaFlushBytes  = 512
)

// run is shared runner state; only the reader goroutine emits and finishes, others flag cancel or close.
type run struct {
	spec         subagents.LaunchSpec
	events       chan subagents.StreamMsg
	closed       chan struct{} // Close was called: unblocks a send nobody will read
	closeOnce    sync.Once
	done         chan struct{}
	comp         subagents.Completion
	terminal     bool
	started      time.Time
	firstTokenMS int64
	text         strings.Builder
	reasoning    strings.Builder
	pendingKind  string
	pending      strings.Builder
	pendingAt    time.Time
	usage        meter.Usage
	canceled     atomic.Bool
	sessionID    string
	errMu        sync.Mutex
	bgErr        error
}

func newRun(spec subagents.LaunchSpec) *run {
	return &run{spec: spec, started: time.Now(), events: make(chan subagents.StreamMsg, eventBuffer),
		closed: make(chan struct{}), done: make(chan struct{})}
}

func (r *run) markFirstToken() {
	if r.firstTokenMS == 0 && !r.started.IsZero() {
		r.firstTokenMS = max(int64(1), time.Since(r.started).Milliseconds())
	}
}

// emit flushes any buffered delta and sends one event; it never blocks past Close.
func (r *run) emit(msg subagents.StreamMsg) {
	if msg.Kind == subagents.StreamToolUse {
		r.markFirstToken()
	}
	r.flushPending()
	r.send(msg)
}

func (r *run) send(msg subagents.StreamMsg) {
	if msg.Timestamp.IsZero() {
		msg.Timestamp = time.Now()
	}
	if msg.SessionID == "" {
		msg.SessionID = r.sessionID
	}
	select {
	case r.events <- msg:
	case <-r.closed:
	}
}

func (r *run) emitKind(kind, text string, raw []byte) {
	r.emit(subagents.StreamMsg{Kind: kind, Text: text, Raw: raw})
}

// queueDelta coalesces consecutive text or reasoning deltas within deltaFlushWindow / deltaFlushBytes.
func (r *run) queueDelta(kind, delta string) {
	if delta == "" {
		return
	}
	if r.pendingKind != "" && r.pendingKind != kind {
		r.flushPending()
	}
	if r.pendingKind == "" {
		r.pendingKind = kind
		r.pendingAt = time.Now()
	}
	r.pending.WriteString(delta)
	if r.pending.Len() >= deltaFlushBytes || time.Since(r.pendingAt) >= deltaFlushWindow {
		r.flushPending()
	}
}

func (r *run) flushPending() {
	if r.pendingKind == "" {
		return
	}
	kind, text := r.pendingKind, r.pending.String()
	r.pendingKind = ""
	r.pending.Reset()
	r.send(subagents.StreamMsg{Kind: kind, Text: text})
}

// addText and addThinking both stream (coalesced) and keep the delta, so a cutoff can return what had arrived.
func (r *run) addText(delta string, _ []byte) {
	if delta != "" {
		r.markFirstToken()
	}
	r.text.WriteString(delta)
	r.queueDelta(subagents.StreamText, delta)
}

func (r *run) addThinking(delta string, _ []byte) {
	if delta != "" {
		r.markFirstToken()
	}
	r.reasoning.WriteString(delta)
	r.queueDelta(subagents.StreamThinking, delta)
}

func (r *run) addUsage(u meter.Usage, raw []byte) {
	r.usage = r.usage.Add(u)
	r.emit(subagents.StreamMsg{Kind: subagents.StreamUsage, Usage: &u, Raw: raw})
}

// partial is the streamed reasoning and text, labelled, for a run that did not end ok.
func (r *run) partial() string {
	text, reasoning := r.text.String(), r.reasoning.String()
	if reasoning == "" {
		return text
	}
	if text == "" {
		return "reasoning:\n" + reasoning
	}
	return "reasoning:\n" + reasoning + "\n\ntext:\n" + text
}

// finish records the result, emits done and closes the event channel; only the reader goroutine calls it.
func (r *run) finish(st status.DispatchStatus, kind status.ErrorKind, errText, answer string) {
	if r.canceled.Load() {
		st, kind, errText = status.DispatchCanceled, status.ErrCanceled, firstOf(errText, "canceled")
	}
	r.comp = subagents.Completion{Trace: r.spec.Trace, Status: st, ErrorKind: kind, Error: errText, Route: r.spec.Route,
		Budget: r.spec.Budget, Usage: r.usage, Abilities: r.spec.Abilities, FirstTokenMS: r.firstTokenMS, At: time.Now()}
	r.comp.Evidence.SetTerminal(r.terminal)
	if st == status.DispatchOK {
		r.comp.Answer = answer
	} else {
		r.comp.PartialOutput = r.partial()
	}
	if errText != "" {
		r.emitKind(subagents.StreamError, errText, nil)
	}
	r.emitKind(subagents.StreamDone, string(st), nil)
	close(r.events)
	close(r.done)
}

func (r *run) Events() <-chan subagents.StreamMsg { return r.events }

// Wait returns the completion; a context that ends first is a wait timeout, not a completion.
func (r *run) Wait(ctx context.Context) (subagents.Completion, error) {
	select {
	case <-r.done:
		return r.comp, nil
	case <-ctx.Done():
		return subagents.Completion{}, ctx.Err()
	}
}

func (r *run) markClosed() {
	r.closeOnce.Do(func() { close(r.closed) })
}

// note keeps the first cleanup error from background work so Close can report it.
func (r *run) note(err error) {
	r.errMu.Lock()
	defer r.errMu.Unlock()
	if err != nil && r.bgErr == nil {
		r.bgErr = err
	}
}

func (r *run) lastErr() error {
	r.errMu.Lock()
	defer r.errMu.Unlock()
	return r.bgErr
}

// errorRules map an HTTP status or a message word from opencode to an error kind; the first match wins.
var errorRules = []struct {
	codes []int
	words []string
	kind  status.ErrorKind
}{
	{[]int{http.StatusUnauthorized, http.StatusForbidden}, []string{"unauthorized"}, status.ErrAuth},
	{[]int{http.StatusPaymentRequired}, []string{"quota", "insufficient", "usage limit"}, status.ErrQuota},
	{[]int{http.StatusTooManyRequests}, []string{"rate limit"}, status.ErrRateLimit},
	{nil, []string{"context length", "context window", "prompt is too long"}, status.ErrContext},
}

func classify(code int, msg string) status.ErrorKind {
	low := strings.ToLower(msg)
	for _, rule := range errorRules {
		if slices.Contains(rule.codes, code) || slices.ContainsFunc(rule.words, func(w string) bool {
			return strings.Contains(low, w)
		}) {
			return rule.kind
		}
	}
	if code >= http.StatusInternalServerError {
		return status.ErrTransient
	}
	return status.ErrFatal
}

// tokenUsage is opencode's per-step token count; its output excludes reasoning, the harness's includes it.
type tokenUsage struct {
	Input     int64 `json:"input"`
	Output    int64 `json:"output"`
	Reasoning int64 `json:"reasoning"`
	Cache     struct {
		Read  int64 `json:"read"`
		Write int64 `json:"write"`
	} `json:"cache"`
}

func (t tokenUsage) meter() meter.Usage {
	return meter.Usage{InputTokens: t.Input, OutputTokens: t.Output + t.Reasoning, ReasoningTokens: t.Reasoning,
		CacheReadTokens: t.Cache.Read, CacheWriteTokens: t.Cache.Write, Requests: 1}
}
