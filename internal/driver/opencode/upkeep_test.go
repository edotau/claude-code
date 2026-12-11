package opencode

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestWithSlotBaseURLMultiWire(t *testing.T) {
	cfg := map[string]any{
		"providers": map[string]any{
			"claude-code-anthropic": map[string]any{"settings": map[string]any{"baseURL": "http://127.0.0.1:18765/v1"}},
			"claude-code":           map[string]any{"settings": map[string]any{"baseURL": "http://127.0.0.1:18765/p/qa/v1"}},
			"claude-code-responses": map[string]any{"settings": map[string]any{"baseURL": "http://127.0.0.1:18765/codex/v1"}},
			"claude-code-gemini":    map[string]any{"settings": map[string]any{"baseURL": "http://127.0.0.1:18765/v1beta"}},
		},
	}
	raw, _ := json.Marshal(cfg)
	got := withSlotBaseURL([]string{"OPENCODE_CONFIG_CONTENT=" + string(raw)}, "slot-abcd")
	payload, _ := strings.CutPrefix(got[0], "OPENCODE_CONFIG_CONTENT=")
	var out map[string]any
	if err := json.Unmarshal([]byte(payload), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	provs := out["providers"].(map[string]any)
	want := map[string]string{
		"claude-code-anthropic": "http://127.0.0.1:18765/s/slot-abcd/v1",
		"claude-code":           "http://127.0.0.1:18765/p/qa/s/slot-abcd/v1",
		"claude-code-responses": "http://127.0.0.1:18765/s/slot-abcd/codex/v1",
		"claude-code-gemini":    "http://127.0.0.1:18765/s/slot-abcd/v1beta",
	}
	for id, exp := range want {
		base := provs[id].(map[string]any)["settings"].(map[string]any)["baseURL"].(string)
		if base != exp {
			t.Fatalf("%s baseURL = %q, want %q", id, base, exp)
		}
	}
}
