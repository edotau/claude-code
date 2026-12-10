package inventory

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
)

func TestErrorsAndFetchDatabricksServing(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if got := ClassifyHTTP(http.StatusUnauthorized, nil, ""); got != status.ErrAuth {
		t.Fatalf("ClassifyHTTP(401) = %q; want %q", got, status.ErrAuth)
	}
	if got := ClassifyHTTP(http.StatusBadRequest, []byte("context_length_exceeded"), ""); got != status.ErrContext {
		t.Fatalf("ClassifyHTTP(400 context) = %q; want %q", got, status.ErrContext)
	}
	if got := ClassifyHTTP(http.StatusServiceUnavailable, nil, "10"); got != status.ErrRateLimit {
		t.Fatalf("ClassifyHTTP(503 retry) = %q; want %q", got, status.ErrRateLimit)
	}
	if got := ClassifyHTTP(http.StatusServiceUnavailable, nil, ""); got != ErrUpstream {
		t.Fatalf("ClassifyHTTP(503 plain) = %q; want %q", got, ErrUpstream)
	}
	if got := ClassifyTransport(context.Canceled); got != status.ErrCanceled {
		t.Fatalf("ClassifyTransport(canceled) = %q; want %q", got, status.ErrCanceled)
	}
	if got := ParseRetryAfter("12", now); got != 12*time.Second {
		t.Fatalf("ParseRetryAfter(12) = %v; want 12s", got)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"endpoints":[{"name":"databricks-claude-sonnet-4","task":"llm/v1/chat","state":{"ready":"READY"}},{"name":"bge-embed","task":"llm/v1/embeddings","state":{"ready":"READY"}}]}`))
	}))
	defer srv.Close()
	models, err := FetchDatabricksServing(context.Background(), srv.Client(), srv.URL, "tok")
	if err != nil {
		t.Fatalf("FetchDatabricksServing() error = %v", err)
	}
	if len(models) != 1 || models[0].ID != "claude-sonnet-4" || models[0].Served != "databricks-claude-sonnet-4" || models[0].Wire != route.WireAnthropic || !models[0].Ready {
		t.Fatalf("models = %+v; want 1 ready anthropic claude model", models)
	}
	if _, err := FetchDatabricksServing(context.Background(), srv.Client(), "", ""); err == nil {
		t.Fatal("FetchDatabricksServing(empty host) = nil; want error")
	}
}
