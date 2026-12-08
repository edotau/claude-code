package telemetry

import (
	"context"
	"sync"
	"testing"
)

type spanParentKey struct{}

type memSpan struct {
	name   string
	parent string
	attrs  map[string]any
	errMsg string
	ended  bool
}

func (s *memSpan) SetAttributes(attrs ...SpanAttr) {
	for _, a := range attrs {
		s.attrs[a.Key] = a.Value
	}
}

func (s *memSpan) SetError(msg string) { s.errMsg = msg }
func (s *memSpan) End()                { s.ended = true }

type memTracer struct {
	mu    sync.Mutex
	spans []*memSpan
}

func (t *memTracer) Start(ctx context.Context, name string, attrs ...SpanAttr) (context.Context, Span) {
	parent, _ := ctx.Value(spanParentKey{}).(string)
	sp := &memSpan{name: name, parent: parent, attrs: map[string]any{}}
	sp.SetAttributes(attrs...)
	t.mu.Lock()
	t.spans = append(t.spans, sp)
	t.mu.Unlock()
	label := name
	if st, ok := sp.attrs["workflow.stage"].(string); ok && st != "" {
		label += ":" + st
	}
	return context.WithValue(ctx, spanParentKey{}, label), sp
}

func TestSpanBridgeHierarchyAndClose(t *testing.T) {
	tr := &memTracer{}
	b := NewSpanBridge(t.Context(), tr)

	b.Handle(StageEvent{Kind: "stage_start", Workflow: "parent", Stage: "outer", AgentType: "opencode", Runner: "serve", Depth: 0})
	b.Handle(StageEvent{Kind: "stage_start", Workflow: "child", Stage: "inner", Path: []string{"outer", "child"}, Depth: 1, AgentType: "claude", Runner: "pi", Model: "sonnet"})
	b.Handle(StageEvent{Kind: "tool_call", Workflow: "child", Stage: "inner", Path: []string{"outer", "child"}, Depth: 1, ToolName: "grep"})
	b.Handle(StageEvent{Kind: "tool_result", Workflow: "child", Stage: "inner", Path: []string{"outer", "child"}, Depth: 1, ToolName: "grep"})
	b.Handle(StageEvent{Kind: "stage_usage", Workflow: "child", Stage: "inner", Path: []string{"outer", "child"}, Depth: 1, InputTokens: 120, OutputTokens: 45})
	b.Handle(StageEvent{Kind: "stage_complete", Workflow: "child", Stage: "inner", Path: []string{"outer", "child"}, Depth: 1, Status: "passed", ElapsedMS: 12.5})
	b.Handle(StageEvent{Kind: "stage_complete", Workflow: "parent", Stage: "outer", Depth: 0, Status: "passed", ElapsedMS: 20})
	b.Close()

	if len(tr.spans) != 3 {
		t.Fatalf("expected 3 spans (outer, inner, tool), got %d", len(tr.spans))
	}
	outer := tr.spans[0]
	if outer.attrs["agent.type"] != "opencode" || outer.attrs["agent.runner"] != "serve" {
		t.Fatalf("outer span attrs = %+v", outer.attrs)
	}
	inner := tr.spans[1]
	if inner.parent != "workflow.stage:outer" {
		t.Fatalf("inner span parent = %q, want workflow.stage:outer", inner.parent)
	}
	if inner.attrs["llm.input_tokens"] != int64(120) || inner.attrs["workflow.status"] != "passed" || inner.attrs["agent.type"] != "claude" || inner.attrs["agent.runner"] != "pi" {
		t.Fatalf("inner span attrs = %+v", inner.attrs)
	}
	tool := tr.spans[2]
	if tool.parent != "workflow.stage:inner" || !tool.ended {
		t.Fatalf("tool span = %+v, want parent=workflow.stage:inner ended=true", tool)
	}
	for i, sp := range tr.spans {
		if !sp.ended {
			t.Fatalf("span %d (%s) was not ended", i, sp.name)
		}
	}
}
