package pi

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/logx"
)

func BenchmarkBuildPoolModelsJSON(b *testing.B) {
	models := make([]string, 24)
	facts := make(map[string]PoolModelFacts, len(models))
	for i := range models {
		id := fmt.Sprintf("model-%02d", i)
		models[i] = id
		facts[id] = PoolModelFacts{Thinking: route.ThinkingAdaptive, MinEffort: route.EffortLow, NoStore: true, ContextWindow: 200000, MaxTokens: 16384}
	}
	wires := []route.Wire{route.WireAnthropic, route.WireResponses, route.WireOpenAI, route.WireGemini}
	var specs []PoolProviderSpec
	for _, prof := range []route.ProfileID{"dev", "qa", "prod", "sp-dev", "sp-qa", "sp-prod"} {
		for _, w := range wires {
			specs = append(specs, PoolProviderSpec{
				Wire: w, Profile: prof, BaseURL: "http://127.0.0.1:18765/p/" + string(prof) + "/v1", Models: models, Facts: facts,
			})
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		raw, err := BuildPoolModelsJSON("PI_POOL_TOKEN", specs)
		if err != nil || len(raw) == 0 {
			b.Fatalf("BuildPoolModelsJSON: %v", err)
		}
	}
}

func BenchmarkPiPoolWarmTurn(b *testing.B) {
	dir := b.TempDir()
	mockBin := filepath.Join(dir, "mock-pi")
	script := `#!/usr/bin/env python3
import json, sys
for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    msg = json.loads(line)
    mid = msg.get("id", "")
    typ = msg.get("type", "")
    if typ == "get_state":
        print(json.dumps({"type":"response","id":mid,"success":True,"data":{"sessionId":"bench-sess"}}), flush=True)
    elif typ == "prompt" and mid == "turn-1":
        print(json.dumps({"type":"response","id":mid,"success":True}), flush=True)
        print(json.dumps({"type":"agent_settled"}), flush=True)
    else:
        print(json.dumps({"type":"response","id":mid,"success":True}), flush=True)
`
	if err := os.WriteFile(mockBin, []byte(script), 0o755); err != nil {
		b.Fatal(err)
	}
	pool := NewPool(mockBin, dir, "", nil, 2, PoolOptions{WarmFloor: 1, IdleTTL: time.Minute, Logger: logx.Discard()})
	defer func() { _ = pool.Close() }()

	req := PoolRequest{Provider: "anthropic-dev", Model: "claude-sonnet-5-5", Prompt: "bench", Workdir: dir}
	// Prime one warm worker before timing so benchmark measures warm reuse path.
	if _, err := pool.Run(context.Background(), req, func([]byte) error { return nil }); err != nil {
		b.Fatalf("warmup Run: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := pool.Run(context.Background(), req, func([]byte) error { return nil }); err != nil {
			b.Fatalf("warm Run: %v", err)
		}
	}
}
