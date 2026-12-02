// In-process streaming HTTP one-shot for --tools=false asks on OpenAI, Responses, and Anthropic routes.
package agent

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
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent/retry"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/proxy/translate"
	"github.com/edotau/claude-code/internal/remote/egress"
	"github.com/edotau/claude-code/internal/routing/catalog"
	"github.com/edotau/claude-code/internal/routing/databricks/serving"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/served"
)

const (
	oneShotMaxTokens = 16_000
	oneShotErrCap    = 4 << 10
)

var oneShotClient = httpx.NewClient(0, func() http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 5 * time.Minute
	t.MaxIdleConnsPerHost = 16
	t.IdleConnTimeout = 90 * time.Second
	t.Proxy = egress.Proxy
	// Ping idle HTTP/2 sockets so silently dropped NAT/firewall connections fail fast instead of stalling 5m.
	t.HTTP2 = &http.HTTP2Config{SendPingTimeout: 30 * time.Second, PingTimeout: 10 * time.Second}
	tlsCfg := t.TLSClientConfig.Clone()
	if tlsCfg == nil {
		tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	tlsCfg.ClientSessionCache = tls.NewLRUClientSessionCache(64) // a reconnect resumes TLS instead of a full handshake
	t.TLSClientConfig = tlsCfg
	return t
}(), oneShotRedirect)

// oneShotRedirect refuses, for every provider, a gateway destination or one leaving serving, then SameOriginRedirect.
func oneShotRedirect(req *http.Request, via []*http.Request) error {
	serving := strings.Trim(served.ServingRoot, "/")
	leaves := firstSegment(via[0].URL.Path) == serving && firstSegment(req.URL.Path) != serving
	if served.IsGatewayPath(req.URL.Path) || leaves { // checked first: a gateway hop is fatal, never retried
		return gatewayRefused("refused redirect: it leaves the serving endpoint, and the harness never routes to Unity AI Gateway")
	}
	return httpx.SameOriginRedirect(req, via)
}

func firstSegment(path string) string {
	seg, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	return seg
}

// CanOneShotHTTP reports whether req on (p, model) can stream directly over HTTP without a child CLI.
func CanOneShotHTTP(p *providers.Provider, model string, req RunOptions) bool {
	if p == nil || model == "" || p.Auth.Method() == providers.AuthCLI || !oneShotFlagsOK(req) {
		return false
	}
	_, _, ok := oneShotEndpoint(p, model)
	return ok
}

func oneShotFlagsOK(req RunOptions) bool {
	if req.Tools || req.EnableMemory || req.Fleet || req.Persona != nil || req.Pack != nil {
		return false
	}
	return cmp.Or(req.SessionID, req.DebugFile) == "" &&
		len(req.Env)+len(req.GoogleTools)+len(req.Agents) == 0
}

// oneShotEndpoint selects the best streaming HTTP dialect and URL for (p, model).
func oneShotEndpoint(p *providers.Provider, model string) (dialect, url string, ok bool) {
	if base, has := providers.AnthropicRoute(p, model); has {
		return providers.ProtocolAnthropic, served.EndpointURL(base, providers.ProtocolAnthropic, model, false), true
	}
	if base, has := p.Route(providers.ProtocolResponses); has && (p.Protocol == providers.ProtocolResponses || providers.ServesResponses(p, model)) {
		return providers.ProtocolResponses, strings.TrimRight(base, "/") + "/responses", true
	}
	if base, has := p.Route(providers.ProtocolOpenAI); has {
		return providers.ProtocolOpenAI, strings.TrimRight(base, "/") + "/chat/completions", true
	}
	return "", "", false
}

// OneShotHTTP executes a tool-less single-turn prompt over streaming HTTP, returning a standard wire.Result.
func OneShotHTTP(ctx context.Context, t providers.Target, req RunOptions, sink wire.Sink) (wire.Result, error) {
	dialect, url, ok := oneShotEndpoint(t.Provider, t.Model)
	if !ok {
		return wire.Result{}, errors.New("no supported HTTP one-shot dialect")
	}
	if served.IsGatewayPath(url) || served.IsGatewayModel(t.Model) ||
		t.Provider.Preset == providers.PresetDatabricks && catalog.GatewayIDs(t.Provider)[providers.MenuID(t.Model)] {
		return wire.Result{}, gatewayRefused(served.GatewayRefusal(t.Model))
	}
	payload, err := oneShotBody(dialect, t.Model, req)
	if err != nil {
		return wire.Result{}, err
	}
	resp, err := sendOneShot(ctx, t.Provider, dialect, url, payload)
	if err != nil {
		err = markGatewayOnly(t, err)
		return wire.Result{Provider: t.Provider.Name, Model: t.Model}, err
	}
	defer resp.Body.Close()
	var answer strings.Builder
	w := io.MultiWriter(wire.SinkWriter(sink), &answer)
	usage, served, err := parseOneShotStream(dialect, resp.Body, w)
	res := wire.Result{Provider: t.Provider.Name, Model: cmp.Or(served, t.Model), Answer: answer.String(), Usage: usage}
	if served != "" {
		res.Reported = strings.TrimSpace(served)
	}
	return res, err
}

// gatewayRefused is the fatal refusal of a gateway-only model: no retry, fallback or credential refresh follows it.
func gatewayRefused(msg string) error {
	return &retry.Error{Kind: retry.KindFatal, Err: errors.New(msg)}
}

// markGatewayOnly marks the model a Databricks gateway-only 403 names and turns that 403 into the refusal.
func markGatewayOnly(t providers.Target, err error) error {
	var he *oneShotHTTPErr
	if t.Provider.Preset != providers.PresetDatabricks || !errors.As(err, &he) {
		return err
	}
	id, ok := serving.GatewayOnly(he.status, he.msg)
	if !ok {
		return err
	}
	if rerr := catalog.RecordGateway(t.Provider, id, time.Now()); rerr != nil {
		fmt.Fprintf(os.Stderr, "%s: record gateway %s: %v\n", t.Provider.Name, id, rerr)
	}
	return gatewayRefused(served.GatewayRefusal(t.Model))
}

func oneShotBody(dialect, model string, req RunOptions) ([]byte, error) {
	prompt, err := AttachInline(req.Prompt, req.Attach)
	if err != nil {
		return nil, err
	}
	if !strings.Contains(prompt, req.OutputSchema) {
		prompt += wire.SchemaInstruction(req.OutputSchema)
	}
	sys := strings.TrimSpace(strings.Join([]string{req.SystemPrompt, req.AppendSystemPrompt}, "\n"))
	switch dialect {
	case providers.ProtocolAnthropic, providers.ProtocolResponses:
		body := map[string]any{"model": model, "input": prompt, "stream": true}
		sysKey, effKey := "instructions", "reasoning"
		if dialect == providers.ProtocolAnthropic {
			delete(body, "input")
			body["max_tokens"] = oneShotMaxTokens
			body["messages"] = []map[string]string{{"role": "user", "content": prompt}}
			sysKey, effKey = "system", "output_config"
		}
		if sys != "" {
			body[sysKey] = sys
		}
		if req.Effort != "" {
			body[effKey] = map[string]string{"effort": req.Effort}
		}
		return json.Marshal(body)
	default:
		msgs := []map[string]string{{"role": "user", "content": prompt}}
		if sys != "" {
			msgs = []map[string]string{{"role": "system", "content": sys}, msgs[0]}
		}
		body := map[string]any{"model": model, "messages": msgs, "stream": true}
		if !strings.Contains(strings.ToLower(model), "gemini") {
			body["stream_options"] = map[string]bool{"include_usage": true}
			if req.Effort != "" {
				body["reasoning_effort"] = req.Effort
			}
		}
		return json.Marshal(body)
	}
}

type oneShotHTTPErr struct {
	status int
	after  time.Duration
	hint   retry.ShouldRetry
	code   string
	msg    string
}

func (e *oneShotHTTPErr) Error() string                  { return e.msg }
func (e *oneShotHTTPErr) StatusCode() int                { return e.status }
func (e *oneShotHTTPErr) RetryAfter() time.Duration      { return e.after }
func (e *oneShotHTTPErr) ShouldRetry() retry.ShouldRetry { return e.hint }
func (e *oneShotHTTPErr) ErrorCode() string              { return e.code }

func bodyErrorCode(body []byte) string {
	var b struct {
		Code  string `json:"error_code"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &b) != nil {
		return ""
	}
	return strings.ToLower(cmp.Or(b.Error.Code, b.Code))
}

func oneShotOutputLimit() error {
	return &retry.Error{Kind: retry.KindFatal, Budget: retry.BudgetOutput,
		Err: errors.New("one-shot answer cut off at the output token limit")}
}

func sendOneShot(ctx context.Context, p *providers.Provider, dialect, url string, payload []byte) (*http.Response, error) {
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Accept", "text/event-stream")
	if dialect == providers.ProtocolAnthropic {
		hreq.Header.Set("anthropic-version", "2023-06-01")
	}
	if err := providers.Authorize(ctx, p, hreq.Header); err != nil {
		return nil, err
	}
	resp, err := oneShotClient.Do(hreq)
	if err != nil {
		if h := egress.HostContext(ctx); h != "" {
			egress.Invalidate(h)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if t, ok := oneShotClient.Transport.(*http.Transport); ok {
			t.CloseIdleConnections()
		}
		// http.Client wraps a CheckRedirect error in *url.Error; keep the fatal kind
		if fatal, ok := errors.AsType[*retry.Error](err); ok {
			return nil, fatal
		}
		return nil, &oneShotHTTPErr{msg: err.Error()}
	}
	if resp.StatusCode == http.StatusOK {
		return resp, nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, oneShotErrCap))
	after, _ := textutil.HeaderRetryAfter(resp.Header, time.Now())
	return nil, &oneShotHTTPErr{
		status: resp.StatusCode, after: max(after, 0),
		hint: retry.ParseShouldRetry(resp.Header.Get("X-Should-Retry")),
		code: bodyErrorCode(raw),
		msg:  fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw[:min(len(raw), 600)]))),
	}
}

func parseOneShotStream(dialect string, r io.Reader, w io.Writer) (wire.Usage, string, error) {
	var usage wire.Usage
	var served string
	var done bool
	var limit error // a chat stream's output-limit end, held until the usage chunk that follows it is read
	br := bufio.NewReader(r)
	for {
		line, readErr := br.ReadBytes('\n')
		if dialect == providers.ProtocolOpenAI {
			line = translate.FlattenChatStreamLine(line)
		}
		data, ok := sseDataLine(line)
		if ok {
			stop, err := applyOneShotData(dialect, data, w, &usage, &served, &done)
			if chatOutputLimit(dialect, err) {
				limit, err = err, nil
			}
			if err != nil {
				return usage, served, err
			}
			if stop {
				return usage, served, limit
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return usage, served, readErr
		}
	}
	if done {
		return usage, served, limit
	}
	return usage, served, fmt.Errorf("one-shot stream ended before terminal event: %w", io.ErrUnexpectedEOF)
}

// chatOutputLimit reports err as a chat stream's finish_reason "length"; its usage chunk comes after that chunk.
func chatOutputLimit(dialect string, err error) bool {
	return dialect == providers.ProtocolOpenAI && err != nil && retry.BudgetOf(err) == retry.BudgetOutput
}

func sseDataLine(line []byte) ([]byte, bool) {
	data, ok := bytes.CutPrefix(bytes.TrimRight(line, "\r\n"), []byte("data:"))
	data = bytes.TrimSpace(data)
	return data, ok && len(data) > 0
}

func applyOneShotData(dialect string, data []byte, w io.Writer, usage *wire.Usage, served *string, done *bool) (bool, error) {
	if bytes.Equal(data, []byte("[DONE]")) {
		*done = true
		return true, nil
	}
	switch dialect {
	case providers.ProtocolAnthropic:
		return applyAnthropicSSE(data, w, usage, served, done)
	case providers.ProtocolResponses:
		return applyResponsesSSE(data, w, usage, served, done)
	default:
		return applyChatSSE(data, w, usage, served, done)
	}
}

func nonNullJSON(raw *json.RawMessage) []byte {
	if raw == nil {
		return nil
	}
	trimmed := bytes.TrimSpace(*raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	return trimmed
}

type chatSSEChoice struct {
	Delta struct {
		Content string `json:"content"`
	} `json:"delta"`
	FinishReason string `json:"finish_reason"`
}

func applyChatSSE(data []byte, w io.Writer, usage *wire.Usage, served *string, done *bool) (bool, error) {
	var chunk struct {
		Model   string          `json:"model"`
		Choices []chatSSEChoice `json:"choices"`
		Usage   *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
		Error *json.RawMessage `json:"error"`
	}
	if json.Unmarshal(data, &chunk) != nil {
		return false, nil
	}
	if errRaw := nonNullJSON(chunk.Error); len(errRaw) > 0 {
		return false, fmt.Errorf("upstream error mid-stream: %s", errRaw)
	}
	*served = cmp.Or(chunk.Model, *served)
	if chunk.Usage != nil {
		usage.InputTokens, usage.OutputTokens = chunk.Usage.PromptTokens, chunk.Usage.CompletionTokens
	}
	return false, writeChatChoices(chunk.Choices, w, done)
}

func writeChatChoices(choices []chatSSEChoice, w io.Writer, done *bool) error {
	limit := false
	for _, ch := range choices {
		if ch.FinishReason != "" {
			*done = true
			limit = limit || ch.FinishReason == "length"
		}
		if _, err := io.WriteString(w, ch.Delta.Content); err != nil {
			return err
		}
	}
	if limit {
		return oneShotOutputLimit()
	}
	return nil
}

func applyResponsesSSE(data []byte, w io.Writer, usage *wire.Usage, served *string, done *bool) (bool, error) {
	var ev struct {
		Type     string `json:"type"`
		Delta    string `json:"delta"`
		Response *struct {
			Model string `json:"model"`
			Usage *struct {
				InputTokens  int `json:"input_tokens"`
				OutputTokens int `json:"output_tokens"`
			} `json:"usage"`
		} `json:"response"`
	}
	if json.Unmarshal(data, &ev) != nil {
		return false, nil
	}
	switch ev.Type {
	case "response.output_text.delta":
		_, err := io.WriteString(w, ev.Delta)
		return false, err
	case "response.completed":
		*done = true
		if ev.Response != nil {
			*served = cmp.Or(ev.Response.Model, *served)
			if ev.Response.Usage != nil {
				usage.InputTokens, usage.OutputTokens = ev.Response.Usage.InputTokens, ev.Response.Usage.OutputTokens
			}
		}
		return true, nil
	case "response.failed", "response.incomplete", "error":
		return false, fmt.Errorf("responses stream %s: %s", ev.Type, string(data[:min(len(data), 300)]))
	}
	return false, nil
}

type anthropicSSEEvent struct {
	Type    string `json:"type"`
	Message *struct {
		Model string `json:"model"`
		Usage struct {
			InputTokens         int `json:"input_tokens"`
			OutputTokens        int `json:"output_tokens"`
			CacheCreationTokens int `json:"cache_creation_input_tokens"`
			CacheReadTokens     int `json:"cache_read_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
	Delta *struct {
		Type       string `json:"type"`
		Text       string `json:"text"`
		StopReason string `json:"stop_reason"`
	} `json:"delta"`
	Usage *struct {
		InputTokens         int `json:"input_tokens"`
		OutputTokens        int `json:"output_tokens"`
		CacheCreationTokens int `json:"cache_creation_input_tokens"`
		CacheReadTokens     int `json:"cache_read_input_tokens"`
	} `json:"usage"`
}

func applyAnthropicSSE(data []byte, w io.Writer, usage *wire.Usage, served *string, done *bool) (bool, error) {
	var ev anthropicSSEEvent
	if json.Unmarshal(data, &ev) != nil {
		return false, nil
	}
	switch ev.Type {
	case "message_start":
		applyAnthropicStart(ev, usage, served)
	case "content_block_delta":
		return applyAnthropicDelta(ev, w)
	case "message_delta":
		return false, applyAnthropicMsgDelta(ev, usage)
	case "message_stop":
		*done = true
		return true, nil
	case "error":
		return false, fmt.Errorf("anthropic stream error: %s", string(data[:min(len(data), 300)]))
	}
	return false, nil
}

func applyAnthropicMsgDelta(ev anthropicSSEEvent, usage *wire.Usage) error {
	if u := ev.Usage; u != nil {
		if u.InputTokens > 0 {
			usage.InputTokens = u.InputTokens
		}
		if u.CacheCreationTokens > 0 {
			usage.CacheCreationTokens = u.CacheCreationTokens
		}
		if u.CacheReadTokens > 0 {
			usage.CacheReadTokens = u.CacheReadTokens
		}
		if u.OutputTokens > 0 {
			usage.OutputTokens = u.OutputTokens
		}
	}
	if ev.Delta != nil && ev.Delta.StopReason == "max_tokens" {
		return oneShotOutputLimit()
	}
	return nil
}

func applyAnthropicStart(ev anthropicSSEEvent, usage *wire.Usage, served *string) {
	if ev.Message == nil {
		return
	}
	*served = ev.Message.Model
	u := ev.Message.Usage
	usage.InputTokens, usage.OutputTokens = u.InputTokens, u.OutputTokens
	usage.CacheCreationTokens, usage.CacheReadTokens = u.CacheCreationTokens, u.CacheReadTokens
}

func applyAnthropicDelta(ev anthropicSSEEvent, w io.Writer) (bool, error) {
	if ev.Delta == nil || ev.Delta.Type != "text_delta" {
		return false, nil
	}
	_, err := io.WriteString(w, ev.Delta.Text)
	return false, err
}
