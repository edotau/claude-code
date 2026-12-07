package opencode

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/edotau/claude-code/internal/core/servers"
)

// One missed health check leaves the server and its sessions alone; the next good one clears the miss and the backoff.
func TestCheckHealthOneMissKeepsTheServer(t *testing.T) {
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer ts.Close()
	s := &slot{tag: "warm-1", srv: &server{base: ts.URL}, status: servers.ServerUp, seated: true}
	p := &Pool{slots: []*slot{s}, life: context.Background(), failed: 2}

	p.checkHealth()
	if s.misses != 1 || s.status != servers.ServerUp || !s.seated || len(p.slots) != 1 || p.failed != 2 {
		t.Fatalf("after one miss: misses=%d status=%s seated=%v slots=%d failed=%d", s.misses, s.status, s.seated, len(p.slots), p.failed)
	}
	p.checkHealth()
	if s.misses != 0 || !s.healthy || p.failed != 0 || !p.retryAt.IsZero() {
		t.Fatalf("after a good check: misses=%d healthy=%v failed=%d retryAt=%s", s.misses, s.healthy, p.failed, p.retryAt)
	}
}
