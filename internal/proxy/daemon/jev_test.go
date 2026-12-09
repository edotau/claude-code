package daemon

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/proc"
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

	fwd := newJevForwarder(deadURL, "", nil)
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

func TestJevForwarderShortCircuitsDuringActiveTraining(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ready","model":"jev-test"}`)
	}))
	defer upstream.Close()

	stateDir := t.TempDir()
	holdPath := proc.TrainingHoldPath(stateDir)
	if _, err := proc.AcquireTrainingHold(holdPath, os.Getpid(), "v11"); err != nil {
		t.Fatalf("AcquireTrainingHold: %v", err)
	}
	srv, err := New(Config{
		Walker:      stubJevWalker{},
		Planner:     stubJevPlanner{},
		Sessions:    stubJevSessions{},
		StateDir:    stateDir,
		JevUpstream: upstream.URL,
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	mux := srv.Handler()

	recAsk := httptest.NewRecorder()
	mux.ServeHTTP(recAsk, httptest.NewRequest(http.MethodPost, "http://127.0.0.1"+jevSystemOnePath, strings.NewReader(`{}`)))
	recHealth := httptest.NewRecorder()
	mux.ServeHTTP(recHealth, httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+jevHealthPath, nil))
	if recAsk.Code != http.StatusServiceUnavailable || recHealth.Code != http.StatusServiceUnavailable || hits.Load() != 0 {
		t.Fatalf("during training: ask=%d health=%d hits=%d, want 503/503/0", recAsk.Code, recHealth.Code, hits.Load())
	}

	if _, err := proc.ReleaseTrainingHold(holdPath, os.Getpid()); err != nil {
		t.Fatalf("ReleaseTrainingHold: %v", err)
	}
	recResume := httptest.NewRecorder()
	mux.ServeHTTP(recResume, httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+jevHealthPath, nil))
	if recResume.Code != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("after release: code=%d hits=%d, want 200/1", recResume.Code, hits.Load())
	}
}

func TestJevForwarderCooldownRecoveryAndPayloadCap(t *testing.T) {
	var hits atomic.Int32
	var receivedBytes atomic.Int64
	oversized := strings.Repeat("x", jevMaxPayloadBytes+1024)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		n, _ := io.Copy(io.Discard, r.Body)
		receivedBytes.Store(n)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, oversized)
	}))
	defer upstream.Close()

	fwd := newJevForwarder(upstream.URL, "", nil)
	fwd.holdUntilNs.Store(time.Now().Add(time.Minute).UnixNano())
	recHold := httptest.NewRecorder()
	fwd.serve(recHold, httptest.NewRequest(http.MethodPost, jevSystemOnePath, strings.NewReader(`{}`)))
	if recHold.Code != http.StatusServiceUnavailable || hits.Load() != 0 {
		t.Fatalf("during cooldown: code=%d hits=%d, want 503/0", recHold.Code, hits.Load())
	}

	// Expire breaker hold without sleeping and verify upstream forwarding + 4 MiB request/response cap.
	fwd.holdUntilNs.Store(time.Now().Add(-time.Millisecond).UnixNano())
	recOK := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, jevSystemOnePath, strings.NewReader(oversized))
	req.Header.Set("Content-Type", "application/json")
	fwd.serve(recOK, req)
	if recOK.Code != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("after cooldown: code=%d hits=%d, want 200/1", recOK.Code, hits.Load())
	}
	if receivedBytes.Load() != jevMaxPayloadBytes {
		t.Fatalf("upstream received %d bytes, want capped %d", receivedBytes.Load(), jevMaxPayloadBytes)
	}
	if recOK.Body.Len() != jevMaxPayloadBytes {
		t.Fatalf("downstream received %d bytes, want capped %d", recOK.Body.Len(), jevMaxPayloadBytes)
	}
}
