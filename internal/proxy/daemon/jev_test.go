package daemon

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/proxy/ladder"
)

type stubJevWalker struct{}

func (stubJevWalker) Serve(context.Context, ladder.Call, http.ResponseWriter) ladder.Result {
	return ladder.Result{}
}

type stubJevPlanner struct{}

func (stubJevPlanner) Plan(context.Context, PlanInput) (route.RoutePlan, error) {
	return route.RoutePlan{}, nil
}

type stubJevSessions struct{}

func (stubJevSessions) Validate(string) (auth.SessionClaims, error) { return auth.SessionClaims{}, nil }
func (stubJevSessions) Count() int                                  { return 0 }

func newJevTestServer(t *testing.T, upstream string) *Server {
	t.Helper()
	srv, err := New(Config{
		Walker:      stubJevWalker{},
		Planner:     stubJevPlanner{},
		Sessions:    stubJevSessions{},
		JevUpstream: upstream,
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	return srv
}

func TestJevForwarderProxiesSystemOneAndHealth(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == jevHealthPath && r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"status":"ready","model":"jev-test"}`)
			return
		}
		if r.URL.Path == jevSystemOnePath && r.Method == http.MethodPost {
			raw, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(raw), `"ping"`) {
				http.Error(w, "missing payload", http.StatusBadRequest)
				return
			}
			_, _ = io.WriteString(w, `{"model":"jev-test","answers":{"ok":{"type":"noul","noul":0.9}}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	mux := newJevTestServer(t, upstream.URL).Handler()

	recHealth := httptest.NewRecorder()
	mux.ServeHTTP(recHealth, httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+jevHealthPath, nil))
	if recHealth.Code != http.StatusOK || !strings.Contains(recHealth.Body.String(), `"ready"`) {
		t.Fatalf("GET /health = %d %q", recHealth.Code, recHealth.Body.String())
	}

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1"+jevSystemOnePath, strings.NewReader(`{"state":{"ping":1}}`))
	req.Header.Set("Content-Type", "application/json")
	recAsk := httptest.NewRecorder()
	mux.ServeHTTP(recAsk, req)
	if recAsk.Code != http.StatusOK || !strings.Contains(recAsk.Body.String(), `"noul":0.9`) {
		t.Fatalf("POST /v1/systemone = %d %q", recAsk.Code, recAsk.Body.String())
	}
	if hits.Load() != 2 {
		t.Fatalf("upstream hits = %d, want 2", hits.Load())
	}

	// Disabled when JevUpstream is empty: /v1/systemone is not registered.
	disabled := newJevTestServer(t, "").Handler()
	recOff := httptest.NewRecorder()
	disabled.ServeHTTP(recOff, httptest.NewRequest(http.MethodPost, "http://127.0.0.1"+jevSystemOnePath, strings.NewReader(`{}`)))
	if recOff.Code != http.StatusNotFound {
		t.Fatalf("disabled POST /v1/systemone = %d, want 404", recOff.Code)
	}
}

func TestJevForwarderCircuitBreakerShortCircuitsUnreachableUpstream(t *testing.T) {
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := closed.URL
	closed.Close()

	fwd := newJevForwarder(deadURL, nil)
	rec1 := httptest.NewRecorder()
	fwd.serve(rec1, httptest.NewRequest(http.MethodGet, jevHealthPath, nil))
	if rec1.Code != http.StatusServiceUnavailable {
		t.Fatalf("first unreachable call = %d, want 503", rec1.Code)
	}
	if fwd.holdUntilNs.Load() <= time.Now().UnixNano() {
		t.Fatal("circuit breaker holdUntilNs not armed after dial failure")
	}

	start := time.Now()
	rec2 := httptest.NewRecorder()
	fwd.serve(rec2, httptest.NewRequest(http.MethodGet, jevHealthPath, nil))
	elapsed := time.Since(start)
	if rec2.Code != http.StatusServiceUnavailable || !strings.Contains(rec2.Body.String(), "cooling down") {
		t.Fatalf("second call during cooldown = %d %q, want 503 cooling down", rec2.Code, rec2.Body.String())
	}
	if elapsed > 20*time.Millisecond {
		t.Fatalf("cooldown short-circuit took %s, want < 20ms", elapsed)
	}
}
