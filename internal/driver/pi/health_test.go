package pi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

func TestWaitHealthyAndStartSetupErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	if err := waitHealthy(context.Background(), srv.URL+"/v1", 0); err != nil {
		t.Fatalf("waitHealthy on local server: %v", err)
	}
	if err := waitHealthy(context.Background(), "not-a-url", 0); err == nil {
		t.Fatal("waitHealthy on invalid URL succeeded, want error")
	}

	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	d, err := New(route.AgentClaude, "/nonexistent/pi", Options{HealthWait: 0})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := d.Start(context.Background(), subagents.LaunchSpec{Route: route.Resolved{Wire: "bogus"}}); err == nil {
		t.Fatal("Start with unknown wire succeeded, want setup error")
	}
	h, err := d.Start(context.Background(), subagents.LaunchSpec{
		Route: route.Resolved{Wire: route.WireAnthropic, Endpoint: deadURL, Model: "fixture-m"},
	})
	if err != nil {
		t.Fatalf("Start with unreachable endpoint returned error %v, want pre-failed handle", err)
	}
	defer func() { _ = h.Close() }()
	comp, err := h.Wait(context.Background())
	if err != nil || comp.Status != status.DispatchFailed || comp.ErrorKind != status.ErrTransient || !strings.Contains(comp.Error, "did not answer") {
		t.Fatalf("failed handle Wait = (%+v, %v), want DispatchFailed/ErrTransient", comp, err)
	}
}
