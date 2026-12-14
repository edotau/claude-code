//go:build regression

package opencode

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

type stubServeLeaseMgr struct {
	base     string
	released atomic.Bool
	dropped  atomic.Bool
}

func (m *stubServeLeaseMgr) Lease(context.Context, servers.LeaseRequest) (servers.LeaseGrant, error) {
	return servers.LeaseGrant{
		Base:  m.base,
		Warm:  true,
		Lease: servers.Lease{Lease: "lease-1", ID: "sess-1", Slot: "slot-1"},
	}, nil
}

func (m *stubServeLeaseMgr) Release(_ context.Context, _ string, drop bool) error {
	m.dropped.Store(drop)
	m.released.Store(true)
	return nil
}

func (m *stubServeLeaseMgr) Leases(context.Context) ([]servers.Lease, error) { return nil, nil }

func newServeHeartbeatFixture(t *testing.T, streamCalls, reconcileCalls *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session/sess-1/prompt":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case "/api/session/sess-1":
			reconcileCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"outcome":""}}`))
		case "/api/event":
			serveFixtureEventStream(w, r, streamCalls.Add(1))
		default:
			http.NotFound(w, r)
		}
	}))
}

func serveFixtureEventStream(w http.ResponseWriter, r *http.Request, attempt int32) {
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	send := func(line string) {
		_, _ = fmt.Fprintln(w, line)
		_, _ = fmt.Fprintln(w)
		if flusher != nil {
			flusher.Flush()
		}
	}
	if attempt == 1 {
		send(`data: {"type":"session.step.started","data":{"sessionID":"sess-1"}}`)
		tick := time.NewTicker(12 * time.Millisecond)
		defer tick.Stop()
		for range 4 {
			select {
			case <-tick.C:
				send(": keep-alive")
			case <-r.Context().Done():
				return
			}
		}
		return
	}
	if attempt == 2 {
		return
	}
	send(`data: {"type":"session.text.delta","data":{"sessionID":"sess-1","delta":"done"}}`)
	send(`data: {"type":"session.step.ended","data":{"sessionID":"sess-1"}}`)
	send(`data: {"type":"session.execution.succeeded","data":{"sessionID":"sess-1"}}`)
}

func TestServeSSEHeartbeatAndBusyStepRegression(t *testing.T) {
	origStream, origStep, origTool := streamSilenceDur, stepSilenceDur, toolSilenceDur
	streamSilenceDur, stepSilenceDur, toolSilenceDur = 25*time.Millisecond, 60*time.Millisecond, 120*time.Millisecond
	t.Cleanup(func() { streamSilenceDur, stepSilenceDur, toolSilenceDur = origStream, origStep, origTool })

	var streamCalls, reconcileCalls atomic.Int32
	srv := newServeHeartbeatFixture(t, &streamCalls, &reconcileCalls)
	t.Cleanup(srv.Close)

	mgr := &stubServeLeaseMgr{base: srv.URL}
	d := New("", Options{Leases: mgr})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	handle, err := d.startServe(ctx, subagents.LaunchSpec{Prompt: "ping"}, nil, nil)
	if err != nil {
		t.Fatalf("startServe: %v", err)
	}
	comp, err := handle.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if err := handle.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if comp.Status != status.DispatchOK || comp.Answer != "done" {
		t.Fatalf("completion = %+v, want DispatchOK with answer done", comp)
	}
	if streamCalls.Load() < 3 || reconcileCalls.Load() < 2 {
		t.Fatalf("streams=%d reconciles=%d, want >=3 streams and >=2 busy reconciles",
			streamCalls.Load(), reconcileCalls.Load())
	}
	if !mgr.released.Load() || mgr.dropped.Load() {
		t.Fatalf("released=%v dropped=%v, want released=true dropped=false",
			mgr.released.Load(), mgr.dropped.Load())
	}
}
