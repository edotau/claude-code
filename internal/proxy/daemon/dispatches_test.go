package daemon

import (
	"context"
	"errors"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/provider/auth"
)

type fakeDispatchMgr struct {
	mu      sync.Mutex
	entries map[ids.DispatchID]DetachedSnapshot
	lines   map[ids.DispatchID][]string
}

func (f *fakeDispatchMgr) Start(_ context.Context, req DetachedStart) (DetachedInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	info := DetachedInfo{ID: req.ID, Agent: req.Agent, Model: req.Model, Status: status.DispatchRunning, PID: 4242}
	f.entries[req.ID] = DetachedSnapshot{Info: info, Dispatch: &subagents.Dispatch{ID: req.ID, Status: status.DispatchRunning, Detached: true}}
	return info, nil
}

func (f *fakeDispatchMgr) Get(_ context.Context, id ids.DispatchID) (DetachedSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	snap, ok := f.entries[id]
	if !ok {
		return DetachedSnapshot{}, ErrDispatchNotFound
	}
	return snap, nil
}

func (f *fakeDispatchMgr) Wait(_ context.Context, id ids.DispatchID) (DetachedSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	snap, ok := f.entries[id]
	if !ok {
		return DetachedSnapshot{}, ErrDispatchNotFound
	}
	snap.Info.Status = status.DispatchOK
	snap.Dispatch.Status = status.DispatchOK
	snap.Dispatch.Answer = "done-answer"
	f.entries[id] = snap
	return snap, nil
}

func (f *fakeDispatchMgr) Cancel(_ context.Context, id ids.DispatchID) (DetachedSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	snap, ok := f.entries[id]
	if !ok {
		return DetachedSnapshot{}, ErrDispatchNotFound
	}
	snap.Info.Status = status.DispatchCanceled
	snap.Dispatch.Status = status.DispatchCanceled
	f.entries[id] = snap
	return snap, nil
}

func (f *fakeDispatchMgr) List(_ context.Context) ([]DetachedInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]DetachedInfo, 0, len(f.entries))
	for _, s := range f.entries {
		out = append(out, s.Info)
	}
	return out, nil
}

func (f *fakeDispatchMgr) Stream(_ context.Context, id ids.DispatchID, onLine func([]byte) error) error {
	f.mu.Lock()
	lines, ok := f.lines[id]
	f.mu.Unlock()
	if !ok {
		return ErrDispatchNotFound
	}
	for _, line := range lines {
		if err := onLine([]byte(line)); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeDispatchMgr) Active() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, s := range f.entries {
		if s.Info.Status == status.DispatchRunning {
			n++
		}
	}
	return n
}

type strictSessions struct{ want string }

func (s strictSessions) Validate(tok string) (auth.SessionClaims, error) {
	if tok != s.want {
		return auth.SessionClaims{}, errors.New("bad token")
	}
	return auth.SessionClaims{}, nil
}

func (s strictSessions) Count() int { return 1 }

func TestDispatchEndpointsAndClient(t *testing.T) {
	id := ids.DispatchID("20261207T224500.000-claude")
	srv, ts := newDispatchTestServer(t, id)
	defer ts.Close()

	if _, err := NewDispatchClient(ts.URL, func() string { return "wrong" }).List(context.Background()); err == nil {
		t.Fatal("expected unauthorized error with wrong token")
	}
	c := NewDispatchClient(ts.URL, func() string { return "tok-1" })
	info, err := c.Start(context.Background(), DetachedStart{
		ID: id, Agent: route.AgentClaude, Model: "claude-sonnet-4-6", Workdir: "/tmp", Task: "hi", Args: []string{"agents"},
	})
	if err != nil || info.PID != 4242 {
		t.Fatalf("Start = %+v, %v", info, err)
	}
	if h := srv.Health(context.Background()); h.Dispatches != 1 {
		t.Fatalf("health dispatches = %d, want 1", h.Dispatches)
	}
	if _, err := c.Get(context.Background(), ids.DispatchID("20261207T224500.999-claude")); !errors.Is(err, ErrDispatchNotFound) {
		t.Fatalf("missing Get err = %v, want ErrDispatchNotFound", err)
	}
	var got []string
	if err := c.Stream(context.Background(), id, func(line []byte) error {
		got = append(got, string(line))
		return nil
	}); err != nil || len(got) != 2 {
		t.Fatalf("Stream = %v, lines = %v", err, got)
	}
	if snap, err := c.Wait(context.Background(), id); err != nil || snap.Dispatch == nil || snap.Dispatch.Answer != "done-answer" {
		t.Fatalf("Wait = %+v, %v", snap, err)
	}
	if canceled, err := c.Cancel(context.Background(), id); err != nil || canceled.Info.Status != status.DispatchCanceled {
		t.Fatalf("Cancel = %+v, %v", canceled, err)
	}
}

func newDispatchTestServer(t *testing.T, id ids.DispatchID) (*Server, *httptest.Server) {
	t.Helper()
	mgr := &fakeDispatchMgr{
		entries: map[ids.DispatchID]DetachedSnapshot{},
		lines:   map[ids.DispatchID][]string{id: {`{"kind":"text","text":"hi"}`, `{"kind":"done"}`}},
	}
	srv, err := New(Config{
		Walker: okWalker{}, Planner: &routeCapturePlanner{},
		Sessions: strictSessions{want: "tok-1"}, Dispatches: mgr,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	srv.status.Store(servers.ServerUp)
	return srv, httptest.NewServer(srv.Handler())
}
