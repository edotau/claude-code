package ladder

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/dialect"
	"github.com/edotau/claude-code/internal/proxy/msg"
	"github.com/edotau/claude-code/internal/proxy/upstream"
)

// clientWriter defers the status line until the first body byte, so a try that fails silently can still move on.
type clientWriter struct {
	rw       http.ResponseWriter
	flusher  http.Flusher
	ctrl     *http.ResponseController
	status   int
	wrote    bool
	sentHead bool
	err      error
	// early is when a stream still waiting on an upstream gets 200 headers; zero turns early headers off.
	early time.Time
	// lastComment is the last early keepalive, so the next wait keeps the 15 s spacing.
	lastComment time.Time
}

func newClientWriter(rw http.ResponseWriter) *clientWriter {
	f, _ := rw.(http.Flusher)
	var ctrl *http.ResponseController
	if f == nil {
		ctrl = http.NewResponseController(rw)
	}
	return &clientWriter{rw: rw, flusher: f, ctrl: ctrl}
}

func (c *clientWriter) Header() http.Header { return c.rw.Header() }

// WriteHeader records the status; it is sent with the first Write.
func (c *clientWriter) WriteHeader(code int) {
	if !c.sentHead {
		c.status = code
	}
}

func (c *clientWriter) Write(p []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if !c.sentHead {
		if c.status == 0 {
			c.status = http.StatusOK
		}
		c.rw.WriteHeader(c.status)
		c.sentHead = true
	}
	c.wrote = true
	n, err := c.rw.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		c.err = err
	}
	return n, err
}

// Flush passes through to the server's flusher so SSE frames reach the client as they are relayed.
func (c *clientWriter) Flush() error {
	if c.err != nil || !c.sentHead {
		return c.err
	}
	if c.flusher != nil {
		c.flusher.Flush()
		return nil
	}
	if err := c.ctrl.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		c.err = err
	}
	return c.err
}

// sseKeepaliveInterval bounds silent reasoning pauses before an SSE comment frame keeps proxies and clients alive.
var sseKeepaliveInterval = 15 * time.Second

// earlyHeadersAfter is when a waiting Gemini-wire stream gets 200 headers: agy retries after 60 s without headers.
var earlyHeadersAfter = 30 * time.Second

// writeComment sends an SSE keepalive, putting 200 stream headers out first; it is no answer, so the walk may move on.
func (c *clientWriter) writeComment() error {
	if c.err != nil {
		return c.err
	}
	if !c.sentHead {
		c.rw.Header().Set("Content-Type", "text/event-stream")
		c.rw.Header().Set("Cache-Control", "no-cache")
		c.rw.WriteHeader(http.StatusOK)
		c.status, c.sentHead = http.StatusOK, true
	}
	if _, err := io.WriteString(c.rw, ": keepalive\n\n"); err != nil {
		c.err = err
		return err
	}
	c.lastComment = time.Now()
	return c.Flush()
}

// whileWaiting runs wait while a goroutine sends early headers and keepalives; wait must not touch c meanwhile.
func (c *clientWriter) whileWaiting(ctx context.Context, wait func()) {
	if c.early.IsZero() || c.wrote {
		wait()
		return
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go c.earlyLoop(ctx, stop, done)
	wait()
	close(stop)
	<-done
}

// pause is the walker's retry pause, kept alive for the client like an upstream wait.
func (c *clientWriter) pause(ctx context.Context, wait time.Duration) (ok bool) {
	c.whileWaiting(ctx, func() { ok = pause(ctx, wait) })
	return ok
}

func (c *clientWriter) earlyLoop(ctx context.Context, stop, done chan struct{}) {
	defer close(done)
	next := c.early
	if c.sentHead {
		next = c.lastComment.Add(sseKeepaliveInterval)
	}
	timer := time.NewTimer(max(time.Until(next), 0))
	defer timer.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-timer.C:
			if c.writeComment() != nil {
				return
			}
			timer.Reset(sseKeepaliveInterval)
		}
	}
}

// keepaliveWriter serializes SSE frames with periodic ": keepalive" comments during long reasoning pauses.
type keepaliveWriter struct {
	mu   sync.Mutex
	out  *clientWriter
	stop chan struct{}
	done chan struct{}
	once sync.Once
}

func startKeepalive(ctx context.Context, out *clientWriter, interval time.Duration) *keepaliveWriter {
	kw := &keepaliveWriter{out: out}
	if interval <= 0 {
		return kw
	}
	kw.stop, kw.done = make(chan struct{}), make(chan struct{})
	go kw.run(ctx, interval)
	return kw
}

func (kw *keepaliveWriter) run(ctx context.Context, interval time.Duration) {
	defer close(kw.done)
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-kw.stop:
			return
		case <-ctx.Done():
			return
		case <-tick.C:
			kw.mu.Lock()
			_, werr := kw.out.Write([]byte(": keepalive\n\n"))
			ferr := kw.out.Flush()
			kw.mu.Unlock()
			if werr != nil || ferr != nil {
				return
			}
		}
	}
}

func (kw *keepaliveWriter) Write(p []byte) (int, error) {
	kw.mu.Lock()
	defer kw.mu.Unlock()
	return kw.out.Write(p)
}

func (kw *keepaliveWriter) Flush() error {
	kw.mu.Lock()
	defer kw.mu.Unlock()
	return kw.out.Flush()
}

func (kw *keepaliveWriter) Close() {
	if kw.stop == nil {
		return
	}
	kw.once.Do(func() { close(kw.stop) })
	<-kw.done
}

// relayStream pipes one upstream SSE body to the client in its wire; cancel or a client write error settles partial.
func relayStream(
	ctx context.Context, src, dst dialect.Codec, resp *upstream.Response,
	out *clientWriter, plain bool, now func() time.Time,
) (meter.Usage, loss.Report, time.Time, *upstream.CallError) {
	var usage meter.Usage
	var firstAt time.Time
	tap := dialect.NewStreamTap(dst, resp.Body, func(ev msg.StreamEvent) {
		if firstAt.IsZero() && streamEventHasOutput(ev) {
			firstAt = now()
		}
		if ev.Usage != nil {
			usage = mergeUsage(usage, *ev.Usage)
		}
	})
	out.Header().Set("Content-Type", "text/event-stream")
	out.Header().Set("Cache-Control", "no-cache")
	out.WriteHeader(resp.StatusCode)
	kw := startKeepalive(ctx, out, sseKeepaliveInterval)
	var rep loss.Report
	var err error
	if plain {
		rep, err = dialect.NormalizeStream(dst, tap, kw)
	} else {
		rep, err = dialect.TranslateStream(dst, src, tap, kw)
	}
	kw.Close()
	closeErr := resp.Body.Close()
	err = errors.Join(err, tap.Finish(), closeErr)
	if ctx.Err() != nil || out.err != nil {
		return usage, rep, firstAt, &upstream.CallError{Kind: upstream.ErrCanceled, Cause: errors.Join(err, out.err, ctx.Err())}
	}
	return usage, rep, firstAt, upstream.AsCallError(err)
}

func streamEventHasOutput(ev msg.StreamEvent) bool {
	switch ev.Kind {
	case msg.EventTextDelta:
		return ev.Text != ""
	case msg.EventThinkingDelta:
		return ev.Thinking != ""
	case msg.EventToolCallStart, msg.EventToolCallDelta:
		return true
	}
	return false
}

// mergeUsage keeps the largest value seen per field, because stream usage events are snapshots.
func mergeUsage(a, b meter.Usage) meter.Usage {
	return meter.Usage{
		InputTokens:      max(a.InputTokens, b.InputTokens),
		OutputTokens:     max(a.OutputTokens, b.OutputTokens),
		CacheReadTokens:  max(a.CacheReadTokens, b.CacheReadTokens),
		CacheWriteTokens: max(a.CacheWriteTokens, b.CacheWriteTokens),
		ReasoningTokens:  max(a.ReasoningTokens, b.ReasoningTokens),
		Requests:         max(a.Requests, b.Requests),
	}
}

// writeError answers in the client's wire with kind, reason and the scrubbed, bounded upstream message.
func writeError(out *clientWriter, wire route.Wire, ce *upstream.CallError) {
	code := ce.StatusCode
	if code == 0 {
		code = statusFor(ce)
	}
	out.Header().Set("Content-Type", "application/json")
	out.WriteHeader(code)
	message := string(ce.Kind)
	if ce.Reason != "" {
		message += ": " + ce.Reason
	}
	if ce.Message != "" {
		message += ": " + ce.Message
	}
	body := errorBody(wire, string(ce.Kind), upstream.OverflowWording(ce, message))
	if out.sentHead { // early headers opened an SSE stream: the error is its last event, and the ledger keeps the code
		body = append(append([]byte(sseErrorPrefix(wire)), body...), "\n\n"...)
		out.status = code
	}
	_, _ = out.Write(body)
}

func sseErrorPrefix(wire route.Wire) string {
	if wire == route.WireAnthropic {
		return "event: error\ndata: "
	}
	return "data: "
}

// setRetryAfter paces client retries in whole seconds, at least 1; zero leaves the header off.
func setRetryAfter(out http.ResponseWriter, wait time.Duration) {
	if wait <= 0 {
		return
	}
	out.Header().Set("Retry-After", strconv.FormatInt(max(int64((wait+time.Second-1)/time.Second), 1), 10))
}

// SetRetryAfter is setRetryAfter for the daemon's no-route reply.
func SetRetryAfter(out http.ResponseWriter, wait time.Duration) { setRetryAfter(out, wait) }

// WriteWireError writes a wire-formatted JSON error response for daemon-level failures (503/401/413).
func WriteWireError(w http.ResponseWriter, wire route.Wire, code int, kind, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(errorBody(wire, kind, message))
}

func statusFor(ce *upstream.CallError) int {
	switch ce.Kind {
	case upstream.ErrTimeout:
		return http.StatusGatewayTimeout
	case upstream.ErrUsage:
		return http.StatusBadRequest
	case upstream.ErrUnserved:
		return http.StatusNotFound
	case upstream.ErrCanceled:
		return 499
	}
	return http.StatusBadGateway
}

func errorBody(wire route.Wire, kind, message string) []byte {
	var doc any
	switch wire {
	case route.WireAnthropic:
		doc = map[string]any{"type": "error", "error": map[string]string{"type": kind, "message": message}}
	case route.WireGemini:
		doc = map[string]any{"error": map[string]string{"status": kind, "message": message}}
	default:
		doc = map[string]any{"error": map[string]string{"type": kind, "code": kind, "message": message}}
	}
	data, _ := json.Marshal(doc)
	return data
}

// lossHeader lists what the request lost on its way to the answering hop, as "<kind>:<path>" entries.
const lossHeader = "X-Harness-Losses"

// lossHeaderMax bounds the header: a request with hundreds of tools must not grow it without limit.
const lossHeaderMax = 16

// setLossHeader replaces the header for this try; reply-side losses are known only after the headers are sent.
func setLossHeader(out *clientWriter, rep loss.Report) {
	if len(rep.Items) == 0 {
		out.Header().Del(lossHeader)
		return
	}
	parts := make([]string, 0, min(len(rep.Items), lossHeaderMax))
	for _, item := range rep.Items[:min(len(rep.Items), lossHeaderMax)] {
		parts = append(parts, string(item.Kind)+":"+item.Path)
	}
	out.Header().Set(lossHeader, strings.Join(parts, ", "))
}
