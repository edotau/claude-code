package ladder

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/dialect"
	"github.com/edotau/claude-code/internal/proxy/upstream"
)

// clientWriter defers the status line until the first body byte, so a try that fails silently can still move on.
type clientWriter struct {
	rw       http.ResponseWriter
	status   int
	wrote    bool
	sentHead bool
	err      error
}

func newClientWriter(rw http.ResponseWriter) *clientWriter { return &clientWriter{rw: rw} }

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
	if err := http.NewResponseController(c.rw).Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		c.err = err
	}
	return c.err
}

// relayStream pipes one upstream SSE body to the client in its wire; cancel or a client write error settles partial.
func relayStream(
	ctx context.Context, src, dst dialect.Codec, resp *upstream.Response, out *clientWriter,
) (meter.Usage, loss.Report, *upstream.CallError) {
	tap := newUsageTap(dst)
	body := io.TeeReader(resp.Body, tap)
	out.Header().Set("Content-Type", "text/event-stream")
	out.Header().Set("Cache-Control", "no-cache")
	out.WriteHeader(resp.StatusCode)
	rep, err := dialect.TranslateStream(dst, src, body, out)
	closeErr := resp.Body.Close()
	usage := tap.finish()
	if err == nil && out.err == nil {
		return usage, rep, nil
	}
	if ctx.Err() != nil || out.err != nil {
		return usage, rep, &upstream.CallError{Kind: upstream.ErrCanceled, Cause: errors.Join(err, out.err)}
	}
	return usage, rep, upstream.AsCallError(errors.Join(err, closeErr))
}

// usageTap decodes a copy of the upstream stream in one goroutine that always ends when finish is called.
type usageTap struct {
	pw    *io.PipeWriter
	done  chan struct{}
	mu    sync.Mutex
	usage meter.Usage
}

func newUsageTap(c dialect.Codec) *usageTap {
	pr, pw := io.Pipe()
	t := &usageTap{pw: pw, done: make(chan struct{})}
	go t.run(c.NewStreamDecoder(pr), pr)
	return t
}

func (t *usageTap) run(dec dialect.StreamDecoder, pr *io.PipeReader) {
	defer close(t.done)
	defer pr.Close()
	for {
		ev, err := dec.Next()
		if err != nil {
			_ = dec.Close()
			return
		}
		if ev.Usage != nil {
			t.mu.Lock()
			t.usage = mergeUsage(t.usage, *ev.Usage)
			t.mu.Unlock()
		}
	}
}

// Write never fails the relay: once the decoder stops, the closed pipe swallows the rest.
func (t *usageTap) Write(p []byte) (int, error) {
	_, _ = t.pw.Write(p)
	return len(p), nil
}

func (t *usageTap) finish() meter.Usage {
	_ = t.pw.Close()
	<-t.done
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.usage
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

// writeError answers in the client's wire with the kind and reason only, never upstream error text.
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
	_, _ = out.Write(errorBody(wire, string(ce.Kind), message))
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
