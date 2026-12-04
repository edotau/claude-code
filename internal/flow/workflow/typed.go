package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

type memoryCtxKey struct{}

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

// RegisterTool binds any capability.FunctionTool into the workflow builtin registry.
func RegisterTool(r *Registry, tool capability.FunctionTool) {
	if r == nil || tool == nil {
		return
	}
	spec := tool.Spec()
	name := tool.Name()
	if name == "" {
		name = spec.Name
	}
	r.Register(name, spec.Description, func(ctx context.Context, _ skilldoc.Stage, vars Vars) (any, error) {
		return tool.Call(ctx, map[string]any(vars))
	})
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
