package telemetry

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// SpanAttr is a vendor-neutral key/value span attribute compatible with OpenTelemetry attributes.
type SpanAttr struct {
	Key   string
	Value any
}

// Span is the minimal span handle needed by SpanBridge; an OTel trace.Span wraps directly into it.
type Span interface {
	SetAttributes(attrs ...SpanAttr)
	SetError(msg string)
	End()
}

// Tracer starts hierarchical spans; wrap otel.Tracer at the application edge so slim binaries stay OTel-free.
type Tracer interface {
	Start(ctx context.Context, name string, attrs ...SpanAttr) (context.Context, Span)
}

// StageEvent is a rank-3 projection of workflow/pattern lifecycle events for SpanBridge.
type StageEvent struct {
	Kind         string
	Workflow     string
	Stage        string
	AgentType    string
	Runner       string
	Model        string
	Path         []string
	Depth        int
	Iteration    int
	Status       string
	ElapsedMS    float64
	ToolName     string
	InputTokens  int64
	OutputTokens int64
	Error        string
	At           time.Time
}

type activeSpan struct {
	ctx  context.Context
	span Span
}

// SpanBridge translates streaming workflow/stage/tool lifecycle events into nested Tracer spans.
type SpanBridge struct {
	mu     sync.Mutex
	root   context.Context
	tracer Tracer
	open   map[string]activeSpan
	order  []string
}

// NewSpanBridge creates a SpanBridge bound to root ctx and tracer; a nil tracer makes Handle and Close safe no-ops.
func NewSpanBridge(ctx context.Context, tracer Tracer) *SpanBridge {
	if ctx == nil {
		ctx = context.Background()
	}
	return &SpanBridge{root: ctx, tracer: tracer, open: map[string]activeSpan{}}
}

// Handle maps one lifecycle event onto span start, attribute updates, error recording, or span end.
func (b *SpanBridge) Handle(ev StageEvent) {
	if b == nil || b.tracer == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch ev.Kind {
	case "iteration_start":
		b.startSpanLocked(iterSpanKey(ev), b.parentCtxLocked(ev), "workflow.iteration", baseAttrs(ev))
	case "iteration_complete":
		b.endSpanLocked(iterSpanKey(ev), ev)
	case "stage_start":
		b.startSpanLocked(stageSpanKey(ev), b.parentCtxLocked(ev), "workflow.stage", stageAttrs(ev))
	case "stage_usage":
		if cur, ok := b.open[stageSpanKey(ev)]; ok {
			cur.span.SetAttributes(
				SpanAttr{Key: "llm.input_tokens", Value: ev.InputTokens},
				SpanAttr{Key: "llm.output_tokens", Value: ev.OutputTokens},
			)
		}
	case "stage_error":
		if cur, ok := b.open[stageSpanKey(ev)]; ok && ev.Error != "" {
			cur.span.SetError(ev.Error)
		}
	case "stage_complete":
		b.endSpanLocked(stageSpanKey(ev), ev)
	case "tool_call":
		parent := b.stageOrParentCtxLocked(ev)
		attrs := append(stageAttrs(ev), SpanAttr{Key: "tool.name", Value: ev.ToolName})
		b.startSpanLocked(toolSpanKey(ev), parent, "workflow.tool", attrs)
	case "tool_result":
		b.endSpanLocked(toolSpanKey(ev), ev)
	case "workflow_done":
		b.closeAllLocked()
	}
}

// Close ends any spans still open (in reverse start order); safe to call multiple times.
func (b *SpanBridge) Close() {
	if b == nil || b.tracer == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closeAllLocked()
}

func (b *SpanBridge) startSpanLocked(key string, parent context.Context, name string, attrs []SpanAttr) {
	if prev, exists := b.open[key]; exists {
		prev.span.End()
	}
	ctx, sp := b.tracer.Start(parent, name, attrs...)
	if sp == nil {
		return
	}
	b.open[key] = activeSpan{ctx: ctx, span: sp}
	b.order = append(b.order, key)
}

func (b *SpanBridge) endSpanLocked(key string, ev StageEvent) {
	cur, ok := b.open[key]
	if !ok {
		return
	}
	var attrs []SpanAttr
	if ev.Status != "" {
		attrs = append(attrs, SpanAttr{Key: "workflow.status", Value: ev.Status})
	}
	if ev.ElapsedMS > 0 {
		attrs = append(attrs, SpanAttr{Key: "workflow.elapsed_ms", Value: ev.ElapsedMS})
	}
	if len(attrs) > 0 {
		cur.span.SetAttributes(attrs...)
	}
	if ev.Error != "" {
		cur.span.SetError(ev.Error)
	}
	cur.span.End()
	delete(b.open, key)
}

func (b *SpanBridge) closeAllLocked() {
	for i := len(b.order) - 1; i >= 0; i-- {
		k := b.order[i]
		if cur, ok := b.open[k]; ok {
			cur.span.End()
			delete(b.open, k)
		}
	}
	b.order = nil
}

func (b *SpanBridge) stageOrParentCtxLocked(ev StageEvent) context.Context {
	if cur, ok := b.open[stageSpanKey(ev)]; ok {
		return cur.ctx
	}
	return b.parentCtxLocked(ev)
}

func (b *SpanBridge) parentCtxLocked(ev StageEvent) context.Context {
	if ev.Iteration > 0 {
		if cur, ok := b.open[iterSpanKey(ev)]; ok {
			return cur.ctx
		}
	}
	// If nested (Path has parent segments), look up the enclosing stage span from deepest prefix upward.
	for i := len(ev.Path); i >= 1; i-- {
		prefix := strings.Join(ev.Path[:i], "/")
		for k, cur := range b.open {
			if strings.HasSuffix(k, "|"+prefix) || k == "stage:"+prefix {
				return cur.ctx
			}
		}
	}
	return b.root
}

func baseAttrs(ev StageEvent) []SpanAttr {
	attrs := []SpanAttr{
		{Key: "workflow.name", Value: ev.Workflow},
		{Key: "workflow.depth", Value: ev.Depth},
	}
	if len(ev.Path) > 0 {
		attrs = append(attrs, SpanAttr{Key: "workflow.path", Value: strings.Join(ev.Path, "/")})
	}
	if ev.Iteration > 0 {
		attrs = append(attrs, SpanAttr{Key: "workflow.iteration", Value: ev.Iteration})
	}
	return attrs
}

func stageAttrs(ev StageEvent) []SpanAttr {
	attrs := baseAttrs(ev)
	if ev.Stage != "" {
		attrs = append(attrs, SpanAttr{Key: "workflow.stage", Value: ev.Stage})
	}
	if ev.AgentType != "" {
		attrs = append(attrs, SpanAttr{Key: "agent.type", Value: ev.AgentType})
	}
	if ev.Runner != "" {
		attrs = append(attrs, SpanAttr{Key: "agent.runner", Value: ev.Runner})
	}
	if ev.Model != "" {
		attrs = append(attrs, SpanAttr{Key: "llm.model", Value: ev.Model})
	}
	return attrs
}

func iterSpanKey(ev StageEvent) string {
	return fmt.Sprintf("iter:%s|%s#%d", ev.Workflow, strings.Join(ev.Path, "/"), ev.Iteration)
}

func stageSpanKey(ev StageEvent) string {
	path := strings.Join(ev.Path, "/")
	if path == "" {
		return "stage:" + ev.Stage
	}
	return "stage:" + path + "/" + ev.Stage
}

func toolSpanKey(ev StageEvent) string {
	return "tool:" + stageSpanKey(ev) + ":" + ev.ToolName
}
