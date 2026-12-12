package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

type (
	memoryCtxKey  struct{}
	toolsCtxKey   struct{}
	sessionCtxKey struct{}
	limiterCtxKey struct{}
	promptCtxKey  struct{}
	eventCtxKey   struct{}
	iterCtxKey    struct{}
	nestCtxKey    struct{}
	traceCtxKey   struct{}
)

type nestState struct {
	path  []string
	depth int
}

// WithMemory attaches a shared memo.Store to ctx for workflow stages and builtins.
func WithMemory(ctx context.Context, store memo.Store) context.Context {
	if store == nil {
		return ctx
	}
	return context.WithValue(ctx, memoryCtxKey{}, store)
}

// MemoryFromContext returns the workflow's shared memo.Store, or nil when unset.
func MemoryFromContext(ctx context.Context) memo.Store {
	if ctx == nil {
		return nil
	}
	store, _ := ctx.Value(memoryCtxKey{}).(memo.Store)
	return store
}

// WorkingMemoryFromContext returns the workflow's memo.WorkingStore if the shared store supports working memory.
func WorkingMemoryFromContext(ctx context.Context) memo.WorkingStore {
	ws, _ := MemoryFromContext(ctx).(memo.WorkingStore)
	return ws
}

// SessionForkerFromContext returns the workflow's memo.SessionForker when the shared store supports COW forks.
func SessionForkerFromContext(ctx context.Context) memo.SessionForker {
	sf, _ := MemoryFromContext(ctx).(memo.SessionForker)
	return sf
}

// WithTools attaches a shared capability.ToolInvoker to ctx for handlers and builtins.
func WithTools(ctx context.Context, invoker capability.ToolInvoker) context.Context {
	if invoker == nil {
		return ctx
	}
	return context.WithValue(ctx, toolsCtxKey{}, invoker)
}

// ToolsFromContext returns the workflow's shared capability.ToolInvoker, or nil when unset.
func ToolsFromContext(ctx context.Context) capability.ToolInvoker {
	if ctx == nil {
		return nil
	}
	inv, _ := ctx.Value(toolsCtxKey{}).(capability.ToolInvoker)
	return inv
}

// WithSession attaches a workflow session ID to ctx for working-memory scoping across stages and loop rounds.
func WithSession(ctx context.Context, sessionID string) context.Context {
	if strings.TrimSpace(sessionID) == "" {
		return ctx
	}
	return context.WithValue(ctx, sessionCtxKey{}, strings.TrimSpace(sessionID))
}

// SessionFromContext returns the active workflow session ID from ctx, or empty when unset.
func SessionFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	sid, _ := ctx.Value(sessionCtxKey{}).(string)
	return sid
}

// WithLimiter attaches a concurrency slot acquirer (e.g. BoundedExecutor.Acquire) to ctx.
func WithLimiter(ctx context.Context, fn func(context.Context) (func(), error)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, limiterCtxKey{}, fn)
}

// LimiterFromContext returns the workflow's shared concurrency limiter, or nil when unset.
func LimiterFromContext(ctx context.Context) func(context.Context) (func(), error) {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(limiterCtxKey{}).(func(context.Context) (func(), error))
	return fn
}

// PromptCaller invokes a configured model/agent with a system prompt and user input.
type PromptCaller interface {
	Prompt(ctx context.Context, systemPrompt, input string) (string, error)
}

// HandlerCapabilities bundles the LLM, tools, and memory handles injected into custom workflow handlers.
type HandlerCapabilities struct {
	LLM       PromptCaller
	Tools     capability.ToolInvoker
	Memory    memo.Store
	SessionID string
}

// WorkingMemory returns the injected Memory store as a memo.WorkingStore when supported; nil-safe on c.
func (c *HandlerCapabilities) WorkingMemory() (memo.WorkingStore, bool) {
	if c == nil || c.Memory == nil {
		return nil, false
	}
	ws, ok := c.Memory.(memo.WorkingStore)
	return ws, ok
}

// HandlerFunc is a composable custom workflow handler receiving input and runtime capabilities.
type HandlerFunc func(ctx context.Context, input string, caps *HandlerCapabilities) (string, error)

// WithPromptCaller attaches a PromptCaller to ctx for custom handlers.
func WithPromptCaller(ctx context.Context, pc PromptCaller) context.Context {
	if pc == nil {
		return ctx
	}
	return context.WithValue(ctx, promptCtxKey{}, pc)
}

// PromptCallerFromContext returns the workflow's PromptCaller, or nil when unset.
func PromptCallerFromContext(ctx context.Context) PromptCaller {
	if ctx == nil {
		return nil
	}
	pc, _ := ctx.Value(promptCtxKey{}).(PromptCaller)
	return pc
}

// WithEventEmitter attaches a stream event callback to ctx so builtins (e.g. review/loop) can emit live events.
func WithEventEmitter(ctx context.Context, fn func(StreamEvent)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, eventCtxKey{}, fn)
}

// EmitEvent forwards ev to the active workflow stream emitter attached to ctx, if any.
func EmitEvent(ctx context.Context, ev StreamEvent) {
	if fn := EventEmitterFromContext(ctx); fn != nil {
		fn(ev)
	}
}

// EventEmitterFromContext returns the active stream event callback attached to ctx, or nil when unset.
func EventEmitterFromContext(ctx context.Context) func(StreamEvent) {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(eventCtxKey{}).(func(StreamEvent))
	return fn
}

// WithNesting attaches hierarchical workflow path and nesting depth to ctx across pattern/subworkflow boundaries.
func WithNesting(ctx context.Context, path []string, depth int) context.Context {
	return withOwnedNesting(ctx, slices.Clone(path), depth)
}

func withOwnedNesting(ctx context.Context, path []string, depth int) context.Context {
	return context.WithValue(ctx, nestCtxKey{}, nestState{path: path, depth: depth})
}

// NestingFromContext returns a copy of the hierarchical path and depth attached to ctx, or (nil, 0) when unset.
func NestingFromContext(ctx context.Context) ([]string, int) {
	if ctx == nil {
		return nil, 0
	}
	st, ok := ctx.Value(nestCtxKey{}).(nestState)
	if !ok {
		return nil, 0
	}
	return slices.Clone(st.path), st.depth
}

// WithTrace attaches a derived subagents.Trace to ctx so nested AsStep subworkflows inherit parent trace IDs.
func WithTrace(ctx context.Context, t subagents.Trace) context.Context {
	return context.WithValue(ctx, traceCtxKey{}, t)
}

// TraceFromContext returns the subagents.Trace attached to ctx, if any.
func TraceFromContext(ctx context.Context) (subagents.Trace, bool) {
	if ctx == nil {
		return subagents.Trace{}, false
	}
	t, ok := ctx.Value(traceCtxKey{}).(subagents.Trace)
	return t, ok
}

func withIteration(ctx context.Context, iter int) context.Context {
	if iter <= 0 {
		return ctx
	}
	return context.WithValue(ctx, iterCtxKey{}, iter)
}

func iterationFromContext(ctx context.Context) int {
	if ctx == nil {
		return 0
	}
	n, _ := ctx.Value(iterCtxKey{}).(int)
	return n
}

// RegisterHandler registers a HandlerFunc into the in-process Builtins slot with full HandlerCapabilities.
func RegisterHandler(r *Registry, name, summary string, h HandlerFunc) {
	if r == nil || h == nil {
		return
	}
	r.Register(name, summary, HandlerFromFunc(h))
}

// HandlerFromFunc adapts a HandlerFunc to a workflow Handler.
func HandlerFromFunc(h HandlerFunc) Handler {
	return func(ctx context.Context, _ skilldoc.Stage, vars Vars) (any, error) {
		caps := &HandlerCapabilities{
			LLM:       PromptCallerFromContext(ctx),
			Tools:     ToolsFromContext(ctx),
			Memory:    MemoryFromContext(ctx),
			SessionID: SessionFromContext(ctx),
		}
		out, err := h(ctx, handlerInputString(vars), caps)
		if err != nil {
			return nil, err
		}
		return map[string]any{"output": out}, nil
	}
}

func handlerInputString(vars Vars) string {
	if s, ok := vars["input"].(string); ok {
		return s
	}
	if len(vars) == 0 {
		return ""
	}
	raw, err := json.Marshal(vars)
	if err != nil {
		return ""
	}
	return string(raw)
}

// Typed adapts a typed Go function to a workflow Handler, decoding Vars into In and normalizing Out for scope lookups.
func Typed[In, Out any](fn func(context.Context, In) (Out, error)) Handler {
	return func(ctx context.Context, _ skilldoc.Stage, vars Vars) (any, error) {
		in, err := decodeVars[In](vars)
		if err != nil {
			return nil, err
		}
		out, err := fn(ctx, in)
		if err != nil {
			return nil, err
		}
		return normalizeOutput(out)
	}
}

func decodeVars[T any](vars Vars) (T, error) {
	var out T
	if len(vars) == 0 {
		return out, nil
	}
	raw, err := json.Marshal(vars)
	if err != nil {
		return out, fmt.Errorf("workflow: encode stage input: %w", err)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("workflow: decode stage input: %w", err)
	}
	return out, nil
}

// normalizeOutput converts structs into JSON-shaped maps/slices so stage.field and when expressions resolve cleanly.
func normalizeOutput(val any) (any, error) {
	if val == nil {
		return nil, nil
	}
	switch val.(type) {
	case map[string]any, []any, string, bool, int, int64, float64:
		return val, nil
	}
	raw, err := json.Marshal(val)
	if err != nil {
		return nil, fmt.Errorf("workflow: encode stage output: %w", err)
	}
	var normalized any
	if err := json.Unmarshal(raw, &normalized); err != nil {
		return nil, fmt.Errorf("workflow: normalize stage output: %w", err)
	}
	return normalized, nil
}

// BuiltinMeta describes one registered workflow builtin for discovery and CLI listing.
type BuiltinMeta struct {
	Name    string `json:"name"`
	Summary string `json:"summary"`
}

// Registry holds named workflow builtin handlers and their summaries.
type Registry struct {
	handlers map[string]Handler
	meta     map[string]BuiltinMeta
}

// NewRegistry constructs an empty builtin registry.
func NewRegistry() *Registry {
	return &Registry{
		handlers: map[string]Handler{},
		meta:     map[string]BuiltinMeta{},
	}
}

// Register binds a raw Handler under name.
func (r *Registry) Register(name, summary string, h Handler) {
	r.handlers[name] = h
	r.meta[name] = BuiltinMeta{Name: name, Summary: summary}
}

// RegisterTyped binds a typed Go function under name using schema-to-struct conversion.
func RegisterTyped[In, Out any](r *Registry, name, summary string, fn func(context.Context, In) (Out, error)) {
	r.Register(name, summary, Typed(fn))
}

// Handlers returns a copy of the registered handler map for Engine.Builtins.
func (r *Registry) Handlers() map[string]Handler {
	return maps.Clone(r.handlers)
}

// List returns all registered builtins sorted by name.
func (r *Registry) List() []BuiltinMeta {
	names := make([]string, 0, len(r.meta))
	for name := range r.meta {
		names = append(names, name)
	}
	slices.Sort(names)
	out := make([]BuiltinMeta, len(names))
	for i, name := range names {
		out[i] = r.meta[name]
	}
	return out
}
