package ladder

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/dialect"
	"github.com/edotau/claude-code/internal/proxy/upstream"
)

type benchOKSender struct {
	reply []byte
}

func (s benchOKSender) Do(_ context.Context, _ upstream.Request) (*upstream.Response, error) {
	return &upstream.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(s.reply)),
	}, nil
}

func (benchOKSender) Remint(context.Context, route.LoginID) bool { return false }

// buildLargeAnthropicBody constructs a realistic ~520 KB Claude Code request body (history + 40 tool schemas).
func buildLargeAnthropicBody(model string) []byte {
	tools := make([]map[string]any, 40)
	for i := range tools {
		tools[i] = map[string]any{
			"name":        fmt.Sprintf("mcp_tool_%02d", i),
			"description": strings.Repeat("Tool documentation and usage notes for agent execution. ", 12),
			"input_schema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":    map[string]any{"type": "string", "description": "Absolute file path in workspace"},
					"query":   map[string]any{"type": "string", "description": "Search pattern or slice expression"},
					"limit":   map[string]any{"type": "integer"},
					"options": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				},
				"required": []string{"path"},
			},
		}
	}
	msgs := make([]map[string]any, 36)
	chunk := strings.Repeat("func exampleLine(ctx context.Context, in string) (string, error) { return in, nil }\n", 140)
	for i := range msgs {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs[i] = map[string]any{
			"role": role,
			"content": []map[string]any{
				{"type": "text", "text": chunk},
			},
		}
	}
	// Marshal with model/stream/max_tokens/thinking at the front as vendor CLIs send them.
	tail, err := json.Marshal(map[string]any{
		"tools":    tools,
		"messages": msgs,
	})
	if err != nil {
		panic(err)
	}
	head := fmt.Sprintf(`{"model":%q,"stream":false,"max_tokens":32000,"thinking":{"type":"adaptive"},`, model)
	return append([]byte(head), tail[1:]...)
}

func benchAIGatewayPlan() route.RoutePlan {
	return route.RoutePlan{
		Schema: 1,
		Hops: []route.Hop{{
			N: 1, Role: route.HopLead,
			Route: route.Resolved{
				Agent: route.AgentClaude, Provider: route.ProviderAIGateway,
				Profile: "gw-digitalbtd-digitalbtd-user-qa", Login: "ai-gateway·gw-digitalbtd-digitalbtd-user-qa",
				Model: "claude-fable-5-2-pre-efs-zdr", Wire: route.WireAnthropic, Surface: route.SurfaceGateway,
			},
		}},
	}
}

func BenchmarkPeekAndWalkSameWire512KB(b *testing.B) {
	body := buildLargeAnthropicBody("claude-fable-5-2")
	reply := []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-fable-5-2","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":12000,"output_tokens":16}}`)
	walker, err := NewWalker(Config{
		Codecs:    dialect.DefaultRegistry(),
		Sender:    benchOKSender{reply: reply},
		Served:    func(route.Resolved) route.ModelID { return "system.ai.claude-fable-5-2-pre-efs-zdr" },
		Surface:   func(route.Resolved) route.Surface { return route.SurfaceGateway },
		Thinking:  func(route.Resolved) route.ThinkingMode { return route.ThinkingAdaptiveOnly },
		MaxOutput: func(route.Resolved) int { return 128000 },
	})
	if err != nil {
		b.Fatal(err)
	}
	plan := benchAIGatewayPlan()
	ctx := context.Background()
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		model, stream := dialect.PeekModelStream(body)
		if model == "" || stream {
			b.Fatalf("unexpected peek: model=%q stream=%v", model, stream)
		}
		rec := httptest.NewRecorder()
		res := walker.Serve(ctx, Call{ID: "bench", Wire: route.WireAnthropic, Body: body, Plan: plan}, rec)
		if res.Err != nil || rec.Code != http.StatusOK {
			b.Fatalf("Serve failed: err=%v code=%d", res.Err, rec.Code)
		}
	}
}
