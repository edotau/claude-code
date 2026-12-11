package ladder

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/proxy/dialect"
	"github.com/edotau/claude-code/internal/proxy/upstream"
)

func TestRelayStreamSSEKeepalive(t *testing.T) {
	prev := sseKeepaliveInterval
	sseKeepaliveInterval = 5 * time.Millisecond
	t.Cleanup(func() { sseKeepaliveInterval = prev })

	pr, pw := io.Pipe()
	go func() {
		defer func() { _ = pw.Close() }()
		time.Sleep(18 * time.Millisecond)
		_, _ = pw.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"model\":\"claude-sonnet-5-5\",\"usage\":{\"input_tokens\":5}}}\n\n"))
		_, _ = pw.Write([]byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
	}()

	reg := dialect.DefaultRegistry()
	codec, err := reg.For("anthropic")
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	out := newClientWriter(rec)
	resp := &upstream.Response{StatusCode: http.StatusOK, Body: pr}
	_, _, _, ce := relayStream(context.Background(), codec, codec, resp, out, false, time.Now)
	if ce != nil {
		t.Fatalf("relayStream error: %v", ce)
	}
	body := rec.Body.String()
	if !strings.Contains(body, ": keepalive\n\n") {
		t.Fatalf("expected SSE keepalive comment in stream, got:\n%s", body)
	}
	if !strings.Contains(body, "message_stop") {
		t.Fatalf("expected message_stop event in stream, got:\n%s", body)
	}
}
