package opencode

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/subagents"
)

func BenchmarkWithSlotBaseURLMultiWire(b *testing.B) {
	cfg := map[string]any{
		"providers": map[string]any{
			"claude-code-anthropic": map[string]any{"settings": map[string]any{"baseURL": "http://127.0.0.1:18765/v1"}},
			"claude-code":           map[string]any{"settings": map[string]any{"baseURL": "http://127.0.0.1:18765/v1"}},
			"claude-code-responses": map[string]any{"settings": map[string]any{"baseURL": "http://127.0.0.1:18765/codex/v1"}},
			"claude-code-gemini":    map[string]any{"settings": map[string]any{"baseURL": "http://127.0.0.1:18765/v1beta"}},
		},
	}
	raw, _ := json.Marshal(cfg)
	env := []string{"PATH=/usr/bin", "OPENCODE_CONFIG_CONTENT=" + string(raw)}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		got := withSlotBaseURL(env, "slot-abcd")
		if len(got) != len(env) {
			b.Fatal("unexpected env len")
		}
	}
}

func BenchmarkOpencodeServeStreamParse(b *testing.B) {
	var sb strings.Builder
	for range 32 {
		sb.WriteString("data: {\"type\":\"session.text.delta\",\"data\":{\"sessionID\":\"sess-1\",\"delta\":\"chunk \"}}\n\n")
	}
	sb.WriteString("data: {\"type\":\"session.step.ended\",\"data\":{\"sessionID\":\"sess-1\",\"tokens\":{\"input\":120,\"output\":64}}}\n\n")
	sb.WriteString("data: {\"type\":\"session.execution.succeeded\",\"data\":{\"sessionID\":\"sess-1\"}}\n\n")
	payload := []byte(sb.String())

	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for range b.N {
		ctx, cancel := context.WithCancel(context.Background())
		sr := &serveRun{run: newRun(subagents.LaunchSpec{}), ctx: ctx, stop: cancel}
		sr.sessionID = "sess-1"
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range sr.events {
			}
		}()
		if !sr.readStream(io.NopCloser(bytes.NewReader(payload))) {
			b.Fatal("readStream did not observe completion")
		}
		<-done
		cancel()
	}
}
