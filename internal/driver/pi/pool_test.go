package pi

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/logx"
)

func TestNormalizeEndpointPreventsDoubledSegments(t *testing.T) {
	cases := []struct {
		wire     route.Wire
		endpoint string
		want     string
	}{
		{route.WireGemini, "http://127.0.0.1:18765/p/prod", "http://127.0.0.1:18765/p/prod/v1beta"},
		{route.WireGemini, "https://host/serving-endpoints/gemini/v1beta/", "https://host/serving-endpoints/gemini/v1beta"},
		{route.WireResponses, "http://127.0.0.1:18765/p/prod/v1/responses", "http://127.0.0.1:18765/p/prod/v1"},
		{route.WireOpenAI, "http://127.0.0.1:18765/p/prod/v1/chat/completions", "http://127.0.0.1:18765/p/prod/v1"},
		{route.WireAnthropic, "http://127.0.0.1:18765/p/prod/v1/messages", "http://127.0.0.1:18765/p/prod"},
	}
	for _, tc := range cases {
		if got := normalizeEndpoint(tc.wire, tc.endpoint); got != tc.want {
			t.Errorf("normalizeEndpoint(%q, %q) = %q, want %q", tc.wire, tc.endpoint, got, tc.want)
		}
	}
	raw, err := BuildPoolModelsJSON("PI_POOL_TOKEN", []PoolProviderSpec{
		{Wire: route.WireGemini, Profile: "prod", BaseURL: "http://127.0.0.1:18765/p/prod/v1beta", Models: []string{"gemini-4-argon"}},
		{Wire: route.WireResponses, Profile: "prod", BaseURL: "http://127.0.0.1:18765/p/prod/v1/responses", Models: []string{"gpt-6-astra"}},
	})
	if err != nil {
		t.Fatalf("BuildPoolModelsJSON: %v", err)
	}
	var doc struct {
		Providers map[string]map[string]any `json:"providers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal pool models: %v", err)
	}
	if got := doc.Providers[PoolProviderName(route.WireGemini, "prod")]["baseUrl"]; got != "http://127.0.0.1:18765/p/prod/v1beta" {
		t.Fatalf("gemini pool baseUrl = %v, want single /v1beta", got)
	}
	if got := doc.Providers[PoolProviderName(route.WireResponses, "prod")]["baseUrl"]; got != "http://127.0.0.1:18765/p/prod/v1" {
		t.Fatalf("responses pool baseUrl = %v, want /v1 without /responses", got)
	}
}

func TestPoolOptionsIdleTrimMaxLevelAndHeaders(t *testing.T) {
	if !slices.Contains(piLevels, "max") {
		t.Fatalf("piLevels missing max: %v", piLevels)
	}
	p := NewPool("/bin/pi", "", "", nil, 8, PoolOptions{
		WarmFloor: 2,
		IdleTTL:   5 * time.Minute,
		Logger:    logx.Discard(),
	})
	now := time.Now()
	p.idle = []*worker{
		{lastUsed: now.Add(-10 * time.Minute)},
		{lastUsed: now.Add(-10 * time.Minute)},
		{lastUsed: now.Add(-1 * time.Minute)},
	}
	dropped := p.takeExpiredIdleLocked(now)
	if len(dropped) != 1 || len(p.idle) != 2 {
		t.Fatalf("idle trim = (dropped=%d, kept=%d), want (1, 2)", len(dropped), len(p.idle))
	}

	prompt, err := poolSetupPrompt(PoolRequest{Dispatch: "20261208T150000.000-claude", AgentType: "copilot", Try: 1})
	if err != nil || !strings.Contains(prompt, `"X-Harness-Agent-Type":"copilot"`) {
		t.Fatalf("poolSetupPrompt = (%q, %v), want X-Harness-Agent-Type", prompt, err)
	}
}

func TestPoolAcquireLIFOAndSpawningCap(t *testing.T) {
	p := NewPool("/nonexistent/pi", "", "", nil, 2, PoolOptions{
		WarmFloor: 1, IdleTTL: 5 * time.Minute, Logger: logx.Discard(),
	})
	defer func() {
		p.mu.Lock()
		p.idle = nil
		p.busy = map[*worker]struct{}{}
		p.mu.Unlock()
		_ = p.Close()
	}()
	cold := &worker{cwd: "/repo", tools: false, lastUsed: time.Now().Add(-10 * time.Minute)}
	hot := &worker{cwd: "/repo", tools: false, lastUsed: time.Now().Add(-10 * time.Second)}
	p.idle = []*worker{cold, hot}
	picked, warm, err := p.acquire(t.Context(), "/repo", false)
	if err != nil || !warm || picked != hot {
		t.Fatalf("acquire = (%p, warm=%v, err=%v), want hot worker %p", picked, warm, err, hot)
	}
	p.mu.Lock()
	p.spawning = 1
	p.mu.Unlock()
	// With 1 busy + 1 spawning == maxWorkers (2), Warm must be a no-op without exceeding capacity.
	p.Warm("/repo", false)
	p.mu.Lock()
	gotSpawning := p.spawning
	p.mu.Unlock()
	if gotSpawning != 1 {
		t.Fatalf("spawning = %d, want 1", gotSpawning)
	}
}
