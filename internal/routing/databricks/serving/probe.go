package serving

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/served"
)

// CheckTarget is one endpoint to probe: ID is what the table shows, Wire the served endpoint name.
type CheckTarget struct {
	ID        string
	Wire      string
	Responses bool
	Missing   bool
	NoStream  bool // a non-chat endpoint cannot stream: it keeps the one non-streaming request
}

// CheckResult is one probe outcome; Status is ok, fail, transient, broken or missing, Tools yes, no or "" (unknown).
type CheckResult struct {
	ID        string    `json:"id"`
	Status    string    `json:"status"`
	HTTP      int       `json:"http"`
	LatencyMS int64     `json:"latency_ms"`
	Tools     string    `json:"tools"`
	Error     string    `json:"error,omitempty"`
	Events    int       `json:"events,omitempty"`
	Bytes     int       `json:"bytes,omitempty"`
	CheckedAt time.Time `json:"checked_at,omitzero"`
}

// CheckOptions tunes Probe; zero values mean http.DefaultClient, 4 workers and a 30s request timeout.
type CheckOptions struct {
	Client       *http.Client
	Concurrency  int
	Timeout      time.Duration
	ClientRoutes bool // opt in to client-equivalent serving routes and larger bounded probe token budgets
}

var pingSchema = map[string]any{"type": "object", "properties": map[string]any{}}

var checkChatTool = map[string]any{"type": "function", "function": map[string]any{
	"name": "ping", "description": assets.DatabricksToolDescription(), "parameters": pingSchema,
}}

var checkResponsesTool = map[string]any{"type": "function", "name": "ping", "description": assets.DatabricksToolDescription(),
	"parameters": pingSchema}

// Probe sends one tiny request per target (bounded concurrency) and returns results in target order.
func Probe(ctx context.Context, p *providers.Provider, targets []CheckTarget, o CheckOptions) ([]CheckResult, error) {
	host := providers.PresetHost(p.Host)
	if host == "" {
		return nil, fmt.Errorf("%s has no https workspace host to probe", p.Name)
	}
	chatBase, respBase := served.BaseURL(host, providers.ProtocolOpenAI), p.Routes[providers.ProtocolResponses]
	if respBase == "" {
		respBase = chatBase
	}
	if o.ClientRoutes {
		if err := checkClientRoutes(p, targets); err != nil {
			return nil, err
		}
	}
	o.Concurrency = max(cmp.Or(o.Concurrency, 4), 1)
	out := make([]CheckResult, len(targets))
	sem := make(chan struct{}, o.Concurrency)
	var wg sync.WaitGroup
	for i, t := range targets {
		if t.Missing {
			out[i] = CheckResult{ID: t.ID, Status: StatusMissing}
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			out[i] = probeOne(ctx, p, o, t, chatBase, respBase)
		}()
	}
	wg.Wait()
	return out, ctx.Err()
}

// checkClientRoutes refuses a provider scope or a present target that has no client route.
func checkClientRoutes(p *providers.Provider, targets []CheckTarget) error {
	if _, err := NewScope(p, ""); err != nil {
		return err
	}
	for _, t := range targets {
		if _, _, err := clientProbeRoute(p, t); !t.Missing && err != nil {
			return err
		}
	}
	return nil
}

// Probe statuses: transient marks a probe lost to a passing condition (timeout, 429, 5xx, mint error), not a verdict.
const StatusTransient = "transient"
const StatusOK, StatusFail, StatusMissing = "ok", "fail", "missing"

// StatusBroken marks a streamed probe that was accepted (2xx) but ended without its wire's terminator.
const StatusBroken = "broken"

var deprecatedEndpointRE = regexp.MustCompile(`This endpoint ([A-Za-z0-9._-]+) is deprecated`)

var gatewayOnlyRE = regexp.MustCompile(`Foundation model endpoint '([A-Za-z0-9._-]+)' is a newly launched model available only via Unity Gateway`)

// UnservedEndpoint is the endpoint and reason ("deprecated") of the explicit 400 not-ours answer.
func UnservedEndpoint(status int, body string) (id, reason string, ok bool) {
	if status != http.StatusBadRequest {
		return "", "", false
	}
	m := deprecatedEndpointRE.FindStringSubmatch(body)
	if m == nil {
		return "", "", false
	}
	return m[1], "deprecated", true
}

// GatewayOnly is the endpoint a 403 names as available only via Unity AI Gateway.
func GatewayOnly(status int, body string) (id string, ok bool) {
	if status != http.StatusForbidden {
		return "", false
	}
	m := gatewayOnlyRE.FindStringSubmatch(body)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// TransientHTTP reports a status that is a passing condition rather than a verdict on the model.
func TransientHTTP(code int) bool {
	return code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500
}

func probeOne(ctx context.Context, p *providers.Provider, o CheckOptions, t CheckTarget, chatBase, respBase string) CheckResult {
	r := CheckResult{ID: t.ID}
	url, body, anthropic, err := probeTarget(p, o, t, chatBase, respBase)
	if err != nil {
		return CheckResult{ID: t.ID, Status: StatusFail, Error: "client route unavailable"}
	}
	call := ProbeCall{URL: url, Body: body(true), Anthropic: anthropic, Responses: t.Responses, Stream: !t.NoStream}
	rep, err := ProbeOnce(ctx, p, o, call)
	r.HTTP, r.LatencyMS = rep.HTTP, rep.LatencyMS
	switch {
	case err != nil:
		r.Status, r.Error = StatusTransient, err.Error()
	case rep.Broken != "":
		r.Status, r.Error, r.Events, r.Bytes = StatusBroken, rep.Broken, rep.Events, rep.Bytes
	case rep.HTTP/100 == 2:
		r.Status, r.Tools = StatusOK, "yes"
	default:
		r.Status, r.Error = StatusFail, fmt.Sprintf("HTTP %d: %s", rep.HTTP, TruncateMsg([]byte(rep.Body)))
		if TransientHTTP(rep.HTTP) {
			r.Status = StatusTransient
			return r
		}
		if _, gw := GatewayOnly(rep.HTTP, rep.Body); rep.Denied || gw { // endpoint verdicts, not tool ones: no retry
			return r
		}
		return retryToolsLess(ctx, p, o, r, ProbeCall{URL: url, Body: body(false), Anthropic: anthropic})
	}
	return r
}

// probeTarget is t's probe URL, body builder and dialect: the workspace routes, or the client's with ClientRoutes.
func probeTarget(p *providers.Provider, o CheckOptions, t CheckTarget, chatBase, respBase string) (string, func(bool) map[string]any, bool, error) {
	if o.ClientRoutes {
		route, dialect, err := clientProbeRoute(p, t)
		body := func(tools bool) map[string]any { return clientProbeBody(t.Wire, dialect, tools) }
		return route, body, dialect == providers.ProtocolAnthropic, err
	}
	if t.Responses {
		return served.EndpointURL(respBase, providers.ProtocolResponses, t.Wire, false), func(tools bool) map[string]any { return responsesBody(t.Wire, tools) }, false, nil
	}
	return served.EndpointURL(chatBase, served.ProtocolInvocations, t.Wire, false), chatBody, false, nil
}

// retryToolsLess resends c without tools after a non-transient failure and folds the verdict into r.
func retryToolsLess(ctx context.Context, p *providers.Provider, o CheckOptions, r CheckResult, c ProbeCall) CheckResult {
	rep2, err2 := ProbeOnce(ctx, p, o, c)
	_, gw := GatewayOnly(rep2.HTTP, rep2.Body)
	switch {
	case err2 == nil && gw: // the endpoint's verdict beats the first attempt's 400
		r.Status, r.HTTP, r.LatencyMS = StatusFail, rep2.HTTP, rep2.LatencyMS
		r.Error = fmt.Sprintf("HTTP %d: %s", rep2.HTTP, TruncateMsg([]byte(rep2.Body)))
	case err2 == nil && rep2.Broken != "":
		r.Status, r.HTTP, r.LatencyMS, r.Error, r.Events, r.Bytes = StatusBroken, rep2.HTTP, rep2.LatencyMS, rep2.Broken, rep2.Events, rep2.Bytes
	case err2 == nil && rep2.HTTP/100 == 2:
		r.Status, r.HTTP, r.LatencyMS, r.Tools, r.Error = StatusOK, rep2.HTTP, rep2.LatencyMS, "no", ""
	case err2 != nil:
		r.Status, r.Error = StatusTransient, "tools-less retry: "+err2.Error()
	case TransientHTTP(rep2.HTTP):
		r.Status, r.HTTP, r.LatencyMS = StatusTransient, rep2.HTTP, rep2.LatencyMS
		r.Error = fmt.Sprintf("tools-less retry: HTTP %d: %s", rep2.HTTP, TruncateMsg([]byte(rep2.Body)))
	}
	return r
}

// clientProbeRoute follows OpenCode's menu partition: explicit Responses, native Claude, then chat.
func clientProbeRoute(p *providers.Provider, t CheckTarget) (string, string, error) {
	dialect := providers.ProtocolOpenAI
	_, claudeRoute := p.Route(providers.ProtocolAnthropic)
	switch {
	case t.Responses:
		dialect = providers.ProtocolResponses
	case claudeRoute && models.FamilyKind(t.ID) == models.FamilyClaude:
		dialect = providers.ProtocolAnthropic
	}
	base, ok := p.Route(dialect)
	if !ok {
		return "", "", errors.New("requested model has no resolved client route")
	}
	return served.EndpointURL(base, dialect, t.Wire, false), dialect, nil
}

func clientProbeBody(model, dialect string, tools bool) map[string]any {
	if dialect == providers.ProtocolResponses {
		b := responsesBody(model, tools)
		b["max_output_tokens"] = 128
		return b
	}
	b := chatBody(false)
	b["model"], b["max_tokens"] = model, 256
	if dialect == providers.ProtocolAnthropic {
		b["max_tokens"] = 32
		if tools {
			b["tools"] = []any{map[string]any{"name": "ping", "description": assets.DatabricksToolDescription(),
				"input_schema": pingSchema}}
			b["tool_choice"] = map[string]any{"type": "auto"}
		}
	} else if tools {
		b["tools"], b["tool_choice"] = []any{checkChatTool}, "auto"
	}
	return b
}

func chatBody(tools bool) map[string]any {
	b := map[string]any{"messages": []map[string]any{{"role": "user", "content": assets.DatabricksProbePrompt()}}, "max_tokens": 8}
	if tools {
		b["tools"], b["tool_choice"] = []any{checkChatTool}, "auto"
	}
	return b
}

func responsesBody(model string, tools bool) map[string]any {
	b := map[string]any{"model": model, "input": assets.DatabricksProbePrompt(), "max_output_tokens": 16}
	if tools {
		b["tools"] = []any{checkResponsesTool}
	}
	return b
}

// budgetExhausted is Databricks' 400 text when a model spends its token budget before the first output token.
const budgetExhausted = "max_tokens or model output limit was reached"

// budgetRetryTokens is the one retry's budget: room for a reasoning model's hidden tokens on a one-word reply.
const budgetRetryTokens = 1024

// ProbeCall is one probe POST; a set Token is sent as the bearer (after p.Headers) instead of minting one.
// Stream sends "stream": true and judges the reply's SSE by its wire: Anthropic, Responses, else chat completions.
type ProbeCall struct {
	URL       string
	Body      map[string]any
	Token     string
	Anthropic bool
	Responses bool
	Stream    bool
}

// ProbeReply is one probe's answer: Body is the reply with credentials scrubbed, Denied a 403 naming a spend budget.
// Broken is set on a 2xx stream that ended without content or its terminator; Events and Bytes count what arrived.
type ProbeReply struct {
	HTTP      int
	LatencyMS int64
	Body      string
	Denied    bool
	Broken    string
	Events    int
	Bytes     int
}

// ProbeOnce sends c, resent once with budgetRetryTokens when a reasoning model ran out; zero options as in Probe.
func ProbeOnce(ctx context.Context, p *providers.Provider, o CheckOptions, c ProbeCall) (ProbeReply, error) {
	o.Client, o.Timeout = cmp.Or(o.Client, http.DefaultClient), cmp.Or(o.Timeout, 30*time.Second)
	if served.IsGatewayPath(c.URL) {
		return ProbeReply{}, errors.New(served.GatewayRefusal("the AI Gateway path " + c.URL))
	}
	r, err := probeRequest(ctx, p, o, c)
	if err != nil || r.HTTP != http.StatusBadRequest || !strings.Contains(r.Body, budgetExhausted) {
		return r, err
	}
	c.Body = maps.Clone(c.Body)
	for _, k := range []string{"max_tokens", "max_output_tokens"} {
		if _, ok := c.Body[k]; ok {
			c.Body[k] = budgetRetryTokens
		}
	}
	return probeRequest(ctx, p, o, c)
}

// probeRequest POSTs c.Body and returns the reply with its latency, or a named transport error.
func probeRequest(ctx context.Context, p *providers.Provider, o CheckOptions, c ProbeCall) (ProbeReply, error) {
	payload := c.Body
	if c.Stream {
		payload = maps.Clone(payload)
		payload["stream"] = true
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ProbeReply{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(raw))
	if err != nil {
		return ProbeReply{}, err
	}
	if err := authorizeProbe(ctx, p, req.Header, c.Token); err != nil {
		return ProbeReply{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Anthropic {
		req.Header.Set("anthropic-version", "2023-06-01")
	}
	client := *o.Client // a redirect would replay p.Headers to another host: report the 3xx instead
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return ProbeReply{LatencyMS: time.Since(start).Milliseconds()}, probeFailure(ctx, err, o.Timeout)
	}
	defer resp.Body.Close()
	if c.Stream && resp.StatusCode/100 == 2 {
		return streamReply(ctx, resp, c, o.Timeout, start)
	}
	msg, err := readBody(ctx, resp, o.Timeout)
	body := scrubCredentials(string(msg), req.Header)
	return ProbeReply{HTTP: resp.StatusCode, LatencyMS: time.Since(start).Milliseconds(), Body: body,
		Denied: resp.StatusCode == http.StatusForbidden && strings.Contains(strings.ToLower(body), "budget")}, err
}

// streamReply reads a 2xx SSE reply to its end; a deadline is a transient error, any other early end is Broken.
func streamReply(ctx context.Context, resp *http.Response, c ProbeCall, timeout time.Duration, start time.Time) (ProbeReply, error) {
	events, n, done, serr := scanStream(resp.Body, c)
	rep := ProbeReply{HTTP: resp.StatusCode, LatencyMS: time.Since(start).Milliseconds(), Events: events, Bytes: n}
	if serr != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return rep, fmt.Errorf("timeout after %s", timeout)
	}
	switch {
	case !done:
		rep.Broken = fmt.Sprintf("stream ended without %s after %d events, %d bytes", terminatorName(c), events, n)
	case events == 0:
		rep.Broken = fmt.Sprintf("stream had no content event before %s (%d bytes)", terminatorName(c), n)
	}
	return rep, nil
}

func terminatorName(c ProbeCall) string {
	switch {
	case c.Anthropic:
		return "message_stop"
	case c.Responses:
		return "response.completed"
	}
	return "[DONE] or a finish_reason"
}

// scanStream counts data frames (terminator excluded) and bytes up to the wire's terminator; err is a read failure.
func scanStream(r io.Reader, c ProbeCall) (events, n int, done bool, err error) {
	cr := &countReader{r: io.LimitReader(r, 1<<20)}
	sc := bufio.NewScanner(cr)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	finished := false // a chat stream with a finish_reason is whole even when the server omits [DONE], as the proxy reads it
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		term, failed, content := frameKind(data, c)
		if failed {
			return events, cr.n, false, nil
		}
		if term {
			return events, cr.n, true, nil
		}
		if !content {
			continue
		}
		events++
		finished = finished || (!c.Anthropic && !c.Responses && strings.Contains(data, `"finish_reason":"`))
	}
	return events, cr.n, finished, sc.Err()
}

// frameKind classes one data payload: the stream's terminator, a failure frame, or a content-bearing one for the wire.
func frameKind(data string, c ProbeCall) (terminator, failed, content bool) {
	if !c.Anthropic && !c.Responses {
		var f struct {
			Error   json.RawMessage   `json:"error"`
			Choices []json.RawMessage `json:"choices"`
		}
		_ = json.Unmarshal([]byte(data), &f)
		hasErr := len(f.Error) > 0 && string(f.Error) != "null"
		return data == "[DONE]", hasErr, len(f.Choices) > 0 && !hasErr
	}
	var f struct {
		Type  string `json:"type"`
		Delta struct {
			StopReason string `json:"stop_reason"`
		} `json:"delta"`
	}
	_ = json.Unmarshal([]byte(data), &f)
	switch {
	case f.Type == "message_stop", f.Type == "response.completed", f.Type == "response.incomplete": // incomplete: budget ran out, a clean end
		return true, false, false
	case f.Type == "error", f.Type == "response.failed":
		return false, true, false
	case c.Anthropic: // max_tokens: a tiny budget spent on hidden thinking is a clean end, as response.incomplete
		return false, false, strings.HasPrefix(f.Type, "content_block") || f.Delta.StopReason == "max_tokens"
	}
	return false, false, strings.Contains(f.Type, "delta") || strings.HasPrefix(f.Type, "response.output")
}

type countReader struct {
	r io.Reader
	n int
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// authorizeProbe sets the bearer from a pre-minted token over p.Headers, else mints through providers.Authorize.
func authorizeProbe(ctx context.Context, p *providers.Provider, h http.Header, tok string) error {
	if tok == "" {
		if err := providers.Authorize(ctx, p, h); err != nil {
			return errors.New("credential: " + err.Error())
		}
		return nil
	}
	h.Set("Authorization", "Bearer "+tok)
	for k, v := range p.Headers {
		h.Set(k, v)
	}
	return nil
}

// scrubCredentials masks every credential h carries wherever the reply echoes it.
func scrubCredentials(s string, h http.Header) string {
	for _, k := range []string{"Authorization", "X-Api-Key", "X-Goog-Api-Key"} {
		if v := strings.TrimPrefix(h.Get(k), "Bearer "); v != "" {
			s = strings.ReplaceAll(s, v, "***")
		}
	}
	return s
}

// probeFailure names a transport failure by kind; the error text itself could echo the URL.
func probeFailure(ctx context.Context, err error, timeout time.Duration) error {
	var ne net.Error
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()):
		return fmt.Errorf("timeout after %s", timeout)
	case errors.As(err, new(*net.DNSError)):
		return errors.New("network error: DNS")
	case errors.As(err, new(*tls.CertificateVerificationError)):
		return errors.New("network error: TLS")
	}
	return errors.New("network error")
}

// readBody reads up to 1MiB; only a 2xx body failure is an error, with text that cannot echo the address.
func readBody(ctx context.Context, resp *http.Response, timeout time.Duration) ([]byte, error) {
	msg, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err == nil || resp.StatusCode/100 != 2 { // a non-2xx status stands even when its body is cut short
		return msg, nil
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return msg, fmt.Errorf("timeout after %s", timeout)
	}
	return msg, errors.New("read response body failed")
}

// TruncateMsg collapses whitespace, drops controls and cuts b to 160 runes for one-line diagnostics.
func TruncateMsg(b []byte) string {
	return textutil.CapRunes(textutil.OneLine(string(b)), 160, "...")
}
