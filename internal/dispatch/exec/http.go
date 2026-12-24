package exec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/proxy/dialect"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

// Wire limits: defaultMaxTokens fills the required max_tokens; errorBodyBytes bounds a kept refusal body.
const (
	defaultMaxTokens = 16000
	errorBodyBytes   = 512
)

// wirePath is the proxy path per client wire, below /p/<profile>/d/<dispatch>; Gemini carries the model in it.
func wirePath(spec subagents.LaunchSpec) (string, bool) {
	switch spec.Route.Wire {
	case route.WireAnthropic:
		return "/v1/messages", true
	case route.WireOpenAI:
		return "/v1/chat/completions", true
	case route.WireResponses:
		return "/v1/responses", true
	case route.WireGemini:
		return "/v1beta/models/" + url.PathEscape(string(spec.Route.Model)) + ":streamGenerateContent", true
	}
	return "", false
}

// HTTP is the driver-less runner: one streaming request to the loopback proxy, which owns caps and usage (D2 a).
type HTTP struct {
	agent    route.AgentID
	base     string
	client   *http.Client
	codecs   *dialect.Registry
	tokenEnv string
}

// HTTPOption adjusts an HTTP runner at construction.
type HTTPOption func(*HTTP)

// WithClient replaces the default loopback-only client.
func WithClient(c *http.Client) HTTPOption { return func(h *HTTP) { h.client = c } }

// WithTokenEnv names the LaunchSpec.Env entry whose value is sent as the proxy session token.
func WithTokenEnv(name string) HTTPOption { return func(h *HTTP) { h.tokenEnv = name } }

// NewHTTP returns the http runner for agent; base is the proxy for a route that carries no endpoint of its own.
func NewHTTP(agent route.AgentID, base string, opts ...HTTPOption) *HTTP {
	h := &HTTP{agent: agent, base: strings.TrimSuffix(base, "/"), codecs: dialect.DefaultRegistry()}
	for _, o := range opts {
		o(h)
	}
	if h.client == nil {
		h.client = httpx.NewLoopbackClient(0)
	}
	return h
}

func (h *HTTP) Agent() route.AgentID                    { return h.agent }
func (h *HTTP) Runners() []route.Runner                 { return []route.Runner{route.RunnerHTTP} }
func (h *HTTP) Abilities() []subagents.AbilityRow       { return nil }
func (h *HTTP) Version(context.Context) (string, error) { return "http", nil }

// kindError types a failure for the hop walker.
type kindError struct {
	kind status.ErrorKind
	msg  string
}

func (e kindError) Kind() status.ErrorKind { return e.kind }
func (e kindError) Error() string          { return e.msg }

func kindErr(k status.ErrorKind, format string, a ...any) error {
	return kindError{kind: k, msg: "http runner: " + fmt.Sprintf(format, a...)}
}

// Start returns once headers arrive, so a refused request has not started and the hop walker may move on.
func (h *HTTP) Start(ctx context.Context, spec subagents.LaunchSpec) (subagents.SessionHandle, error) {
	codec, err := h.codecs.For(spec.Route.Wire)
	path, ok := wirePath(spec)
	if err != nil || !ok {
		return nil, kindErr(status.ErrUsage, "wire %q is not served", spec.Route.Wire)
	}
	if spec.SessionID != "" {
		return nil, kindErr(status.ErrUsage, "a one-shot request keeps no session to resume")
	}
	body, _, err := codec.EncodeRequest(request(spec))
	if err != nil {
		return nil, kindErr(status.ErrUsage, "encode request: %v", err)
	}
	rctx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, h.url(spec, path), bytes.NewReader(body))
	if err != nil {
		cancel()
		return nil, kindErr(status.ErrUsage, "%v", err)
	}
	h.headers(req, spec)
	resp, err := h.send(req, spec.Budget.Stall, cancel)
	if err != nil {
		cancel()
		return nil, err
	}
	s := &httpSession{events: make(chan subagents.StreamMsg, 64), cancel: cancel, done: make(chan struct{})}
	go func() {
		defer func() { _ = resp.Body.Close() }()
		s.pump(rctx, codec.NewStreamDecoder(resp.Body))
	}()
	return s, nil
}

// send bounds the wait for headers by the stall budget, which the event watchdog cannot see before Start returns.
func (h *HTTP) send(req *http.Request, stall time.Duration, cancel context.CancelFunc) (*http.Response, error) {
	var timer *time.Timer
	if stall > 0 {
		timer = time.AfterFunc(stall, cancel)
	}
	resp, err := h.client.Do(req)
	switch {
	case timer != nil && !timer.Stop():
		return nil, stallError(resp, err, stall)
	case err != nil && req.Context().Err() != nil:
		return nil, kindErr(status.ErrCanceled, "%v", err)
	case err != nil:
		return nil, kindErr(status.ErrTransient, "%v", err)
	case resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices:
		return nil, statusError(resp)
	}
	return resp, nil
}

// stallError reports a stall at the headers; a response that raced the timer is already canceled, so it is closed.
func stallError(resp *http.Response, err error, stall time.Duration) error {
	if err == nil {
		err = resp.Body.Close()
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		return kindErr(status.ErrTimeout, "no response headers within the stall budget %v: %v", stall, err)
	}
	return kindErr(status.ErrTimeout, "no response headers within the stall budget %v", stall)
}

func request(spec subagents.LaunchSpec) msg.Request {
	req := msg.Request{
		Model:     spec.Route.Model,
		Messages:  []msg.Message{{Role: msg.RoleUser, Parts: []msg.ContentPart{{Kind: msg.PartText, Text: spec.Prompt}}}},
		MaxTokens: defaultMaxTokens,
		Stream:    true,
	}
	if spec.SystemPrompt != "" {
		req.System = []msg.ContentPart{{Kind: msg.PartText, Text: spec.SystemPrompt}}
	}
	if spec.Route.Effort != "" {
		req.Thinking = &msg.ThinkingConfig{Enabled: true, Effort: spec.Route.Effort}
	}
	return req
}

// url is the route's endpoint, whose token names the dispatch, else the base tagged with profile and dispatch.
func (h *HTTP) url(spec subagents.LaunchSpec, path string) string {
	if spec.Route.Endpoint != "" {
		base := strings.TrimRight(spec.Route.Endpoint, "/")
		if !strings.HasSuffix(base, "/p/"+string(spec.Route.Profile)) {
			base = strings.TrimSuffix(base, "/v1")
		}
		return base + path
	}
	u := h.base
	if spec.Route.Profile != "" {
		u += "/p/" + url.PathEscape(string(spec.Route.Profile))
	}
	if spec.Trace.Dispatch != "" {
		u += "/d/" + url.PathEscape(string(spec.Trace.Dispatch))
	}
	return u + path
}

func (h *HTTP) headers(req *http.Request, spec subagents.LaunchSpec) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if spec.Route.Wire == route.WireAnthropic {
		req.Header.Set("anthropic-version", "2023-06-01")
	}
	token := envValue(spec.Env, h.tokenEnv)
	switch {
	case token == "":
	case spec.Route.Wire == route.WireAnthropic:
		req.Header.Set("x-api-key", token)
	default:
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

func envValue(env []string, name string) string {
	if name == "" {
		return ""
	}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == name {
			return v
		}
	}
	return ""
}

// statusError types a refused request by its HTTP status.
func statusError(resp *http.Response) error {
	b, err := io.ReadAll(io.LimitReader(resp.Body, errorBodyBytes))
	if cerr := resp.Body.Close(); err == nil {
		err = cerr
	}
	text := strings.TrimSpace(string(b))
	if err != nil {
		text += " (read: " + err.Error() + ")"
	}
	kind := status.ErrFatal
	switch c := resp.StatusCode; {
	case c == http.StatusTooManyRequests:
		kind = status.ErrRateLimit
	case c == http.StatusUnauthorized || c == http.StatusForbidden:
		kind = status.ErrAuth
	case c == http.StatusPaymentRequired:
		kind = status.ErrQuota
	case c == http.StatusRequestTimeout || c >= http.StatusInternalServerError:
		kind = status.ErrTransient
	}
	return kindErr(kind, "proxy answered %d: %s", resp.StatusCode, text)
}

// httpSession is one in-flight request; the pump owns the body and closes it through the decoder.
type httpSession struct {
	events chan subagents.StreamMsg
	cancel context.CancelFunc
	done   chan struct{}
	comp   subagents.Completion
}

func (s *httpSession) Events() <-chan subagents.StreamMsg { return s.events }

func (s *httpSession) Steer(context.Context, string) error {
	return kindErr(status.ErrUsage, "a one-shot request cannot be steered")
}

// Cancel aborts the request; text and reasoning already streamed stay with the supervisor.
func (s *httpSession) Cancel(context.Context, status.CancelPhase) error { s.cancel(); return nil }

func (s *httpSession) Close() error { s.cancel(); return nil }

func (s *httpSession) Wait(ctx context.Context) (subagents.Completion, error) {
	select {
	case <-s.done:
		return s.comp, nil
	case <-ctx.Done():
		return subagents.Completion{}, ctx.Err()
	}
}

// pumpState is what one response streamed so far.
type pumpState struct {
	text  strings.Builder
	mixed *strings.Builder
	usage meter.Usage
	stop  msg.StopReason
}

// partial is everything streamed in arrival order; mixed exists only once reasoning interleaves with the text.
func (st *pumpState) partial() string {
	if st.mixed != nil {
		return st.mixed.String()
	}
	return st.text.String()
}

func (st *pumpState) addText(s string) {
	st.text.WriteString(s)
	if st.mixed != nil {
		st.mixed.WriteString(s)
	}
}

func (st *pumpState) addThinking(s string) {
	if st.mixed == nil {
		st.mixed = &strings.Builder{}
		st.mixed.WriteString(st.text.String())
	}
	st.mixed.WriteString(s)
}

// pump forwards events until the message stops, the upstream reports an error, or the read fails.
func (s *httpSession) pump(ctx context.Context, dec dialect.StreamDecoder) {
	defer close(s.done)
	defer close(s.events)
	var st pumpState
	c := &s.comp
	c.Status = status.DispatchFailed
	for c.ErrorKind == "" && c.Status != status.DispatchOK {
		ev, err := dec.Next()
		if err != nil {
			c.ErrorKind, c.Error = status.ErrTransient, "http runner: stream: "+err.Error()
			if ctx.Err() != nil {
				c.ErrorKind = status.ErrCanceled
			}
			break
		}
		s.step(ctx, ev, &st)
	}
	if err := dec.Close(); err != nil && c.Status == status.DispatchOK {
		c.Status, c.ErrorKind, c.Error = status.DispatchFailed, status.ErrTransient, "http runner: close: "+err.Error()
	}
	c.Usage = st.usage
	if c.Status == status.DispatchOK {
		c.Answer = st.text.String()
	} else {
		c.PartialOutput = st.partial()
	}
}

// step folds one neutral event; usage is a snapshot, so it is sent once at the end instead of summed per event.
func (s *httpSession) step(ctx context.Context, ev msg.StreamEvent, st *pumpState) {
	if ev.Usage != nil {
		st.usage = *ev.Usage
	}
	if ev.StopReason != "" {
		st.stop = ev.StopReason
	}
	m := subagents.StreamMsg{}
	switch {
	case ev.Kind == msg.EventMessageStop && s.cut(st):
		m.Kind, m.Text = subagents.StreamError, s.comp.Error
	case ev.Kind == msg.EventMessageStop:
		s.comp.Status = status.DispatchOK
		s.send(ctx, subagents.StreamMsg{Kind: subagents.StreamUsage, Usage: &st.usage})
		m.Kind = subagents.StreamDone
	case ev.Kind == msg.EventError:
		s.comp.ErrorKind, s.comp.Error = status.ErrTransient, "http runner: upstream: "+ev.Error
		m.Kind, m.Text = subagents.StreamError, ev.Error
	case ev.Text != "" && (ev.Kind == msg.EventTextDelta || ev.Kind == msg.EventContentStart):
		m.Kind, m.Text = subagents.StreamText, ev.Text
		st.addText(ev.Text)
	case ev.Thinking != "" && (ev.Kind == msg.EventThinkingDelta || ev.Kind == msg.EventContentStart):
		m.Kind, m.Text = subagents.StreamThinking, ev.Thinking
		st.addThinking(ev.Thinking)
	default:
		return
	}
	s.send(ctx, m)
}

// cut records a refusal, a max_tokens cut or an empty reply as a failure; a finished stream alone is not an answer.
func (s *httpSession) cut(st *pumpState) bool {
	c := &s.comp
	switch {
	case st.stop == msg.StopContentFilter:
		c.ErrorKind, c.Error = status.ErrFatal, "http runner: the model declined the request (refusal)"
	case st.stop == msg.StopMaxTokens:
		c.ErrorKind, c.Error = status.ErrFatal, "http runner: reply cut at max_tokens"
		c.Limit = &meter.LimitHit{Budget: meter.BudgetOutput, Limit: defaultMaxTokens, Unit: "tokens",
			Reason: "reply cut at max_tokens", At: time.Now()}
	case strings.TrimSpace(st.text.String()) == "":
		c.ErrorKind, c.Error = status.ErrFatal, "http runner: empty reply"
	default:
		return false
	}
	return true
}

// send gives up once the request is aborted, so a supervisor that stopped reading never strands the pump.
func (s *httpSession) send(ctx context.Context, m subagents.StreamMsg) {
	m.Timestamp = time.Now()
	select {
	case s.events <- m:
	case <-ctx.Done():
	}
}
