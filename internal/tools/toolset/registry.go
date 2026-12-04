package toolset

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/capability"
)

// RegistryOption configures a Registry at construction time.
type RegistryOption func(*Registry)

// WithTimeout bounds every CallTool execution unless the caller's context already has an earlier deadline.
func WithTimeout(d time.Duration) RegistryOption {
	return func(r *Registry) { r.timeout = d }
}

// WithMiddleware appends call middlewares executed outside-in around every tool invocation.
func WithMiddleware(mw ...capability.Middleware) RegistryOption {
	return func(r *Registry) { r.middleware = append(r.middleware, mw...) }
}

// Registry is a thread-safe catalog of callable FunctionTools implementing capability.ToolInvoker.
type Registry struct {
	mu         sync.RWMutex
	tools      map[string]capability.FunctionTool
	loaders    map[string]lazyToolEntry
	timeout    time.Duration
	middleware []capability.Middleware
}

type lazyToolEntry struct {
	spec   capability.ToolSpec
	loader func() (capability.FunctionTool, error)
}

// NewRegistry builds an empty tool registry with optional timeout and middleware.
func NewRegistry(opts ...RegistryOption) *Registry {
	r := &Registry{
		tools:   make(map[string]capability.FunctionTool),
		loaders: make(map[string]lazyToolEntry),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r
}

// Register adds tool under its unique Name, returning a structured ToolError on invalid or duplicate entries.
func (r *Registry) Register(tool capability.FunctionTool) error {
	if tool == nil {
		return &capability.ToolError{Code: capability.ErrInvalidArgs, Message: "cannot register nil tool"}
	}
	name := strings.TrimSpace(tool.Name())
	if name == "" {
		return &capability.ToolError{Code: capability.ErrInvalidArgs, Message: "tool name cannot be empty"}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hasLocked(name) {
		return &capability.ToolError{Code: capability.ErrInvalidArgs, Tool: name, Message: "tool already registered"}
	}
	r.tools[name] = tool
	return nil
}

// RegisterLazy registers a tool spec whose concrete FunctionTool is constructed on first Get/CallTool and cached.
func (r *Registry) RegisterLazy(spec capability.ToolSpec, loader func() (capability.FunctionTool, error)) error {
	name := strings.TrimSpace(spec.Name)
	if name == "" || loader == nil {
		return &capability.ToolError{Code: capability.ErrInvalidArgs, Tool: name, Message: "lazy tool requires name and loader"}
	}
	spec.Name = name
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hasLocked(name) {
		return &capability.ToolError{Code: capability.ErrInvalidArgs, Tool: name, Message: "tool already registered"}
	}
	r.loaders[name] = lazyToolEntry{spec: spec, loader: loader}
	return nil
}

func (r *Registry) hasLocked(name string) bool {
	if _, ok := r.tools[name]; ok {
		return true
	}
	_, ok := r.loaders[name]
	return ok
}

// Get returns the registered tool by name, materializing a lazy tool on first access.
func (r *Registry) Get(name string) (capability.FunctionTool, bool) {
	tool, err := r.resolveTool(strings.TrimSpace(name))
	return tool, err == nil && tool != nil
}

func (r *Registry) resolveTool(name string) (capability.FunctionTool, error) {
	r.mu.RLock()
	if tool, ok := r.tools[name]; ok {
		r.mu.RUnlock()
		return tool, nil
	}
	entry, lazy := r.loaders[name]
	r.mu.RUnlock()
	if !lazy {
		return nil, nil
	}
	tool, err := entry.loader()
	if err != nil {
		return nil, wrapToolError(name, err)
	}
	if tool == nil {
		return nil, &capability.ToolError{Code: capability.ErrUnavailable, Tool: name, Message: "lazy loader returned nil tool"}
	}
	r.mu.Lock()
	if existing, ok := r.tools[name]; ok {
		r.mu.Unlock()
		return existing, nil
	}
	r.tools[name] = tool
	delete(r.loaders, name)
	r.mu.Unlock()
	return tool, nil
}

// Names returns all registered tool names (eager and lazy) sorted lexicographically.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.tools)+len(r.loaders))
	for name := range r.tools {
		names = append(names, name)
	}
	for name := range r.loaders {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// List returns ToolSpecs for every registered tool (without triggering lazy loaders) sorted by name.
func (r *Registry) List() []capability.ToolSpec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	specs := make([]capability.ToolSpec, 0, len(r.tools)+len(r.loaders))
	for name, tool := range r.tools {
		spec := tool.Spec()
		if spec.Name == "" {
			spec.Name = name
		}
		specs = append(specs, spec)
	}
	for _, entry := range r.loaders {
		specs = append(specs, entry.spec)
	}
	slices.SortFunc(specs, func(a, b capability.ToolSpec) int { return strings.Compare(a.Name, b.Name) })
	return specs
}

// CallTool resolves name, applies configured timeout and middleware, and normalizes errors into *capability.ToolError.
func (r *Registry) CallTool(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
	call := r.invoke
	for i := len(r.middleware) - 1; i >= 0; i-- {
		if r.middleware[i] != nil {
			call = r.middleware[i](call)
		}
	}
	return call(ctx, name, args)
}

func (r *Registry) invoke(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
	tool, err := r.resolveTool(strings.TrimSpace(name))
	if err != nil {
		return nil, err
	}
	if tool == nil {
		return nil, &capability.ToolError{
			Code:       capability.ErrNotFound,
			Tool:       name,
			Message:    fmt.Sprintf("tool %q not found in registry", name),
			Suggestion: "check registered tools via Registry.List()",
		}
	}
	if r.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.timeout)
		defer cancel()
	}
	out, err := tool.Call(ctx, args)
	if err != nil {
		return nil, wrapToolError(name, err)
	}
	return out, nil
}

// WithRetry retries calls that return a retryable ToolError using exponential backoff while respecting ctx.
func WithRetry(maxAttempts int, baseDelay time.Duration) capability.Middleware {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	return func(next capability.CallFunc) capability.CallFunc {
		return func(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
			var lastErr error
			for attempt := 0; attempt < maxAttempts; attempt++ {
				out, err := next(ctx, name, args)
				if err == nil || !IsRetryable(err) || attempt+1 >= maxAttempts {
					return out, err
				}
				lastErr = err
				if err := sleepContext(ctx, baseDelay<<attempt); err != nil {
					return nil, wrapToolError(name, err)
				}
			}
			return nil, lastErr
		}
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

type funcTool[In, Out any] struct {
	spec capability.ToolSpec
	fn   func(context.Context, In) (Out, error)
}

// NewFuncTool wraps a typed Go function as a capability.FunctionTool with JSON map arg/result conversion.
func NewFuncTool[In, Out any](spec capability.ToolSpec, fn func(context.Context, In) (Out, error)) capability.FunctionTool {
	return funcTool[In, Out]{spec: spec, fn: fn}
}

func (t funcTool[In, Out]) Name() string              { return t.spec.Name }
func (t funcTool[In, Out]) Spec() capability.ToolSpec { return t.spec }

func (t funcTool[In, Out]) Call(ctx context.Context, args map[string]any) (map[string]any, error) {
	var in In
	if len(args) > 0 {
		raw, err := json.Marshal(args)
		if err != nil {
			return nil, &capability.ToolError{Code: capability.ErrInvalidArgs, Tool: t.spec.Name, Message: "encode args", Inner: err}
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, &capability.ToolError{Code: capability.ErrInvalidArgs, Tool: t.spec.Name, Message: "decode args", Inner: err}
		}
	}
	out, err := t.fn(ctx, in)
	if err != nil {
		return nil, wrapToolError(t.spec.Name, err)
	}
	return marshalResultMap(t.spec.Name, out)
}

func marshalResultMap(name string, out any) (map[string]any, error) {
	if m, ok := out.(map[string]any); ok {
		return m, nil
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, &capability.ToolError{Code: capability.ErrExecute, Tool: name, Message: "encode output", Inner: err}
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return map[string]any{"result": out}, nil
	}
	return m, nil
}

func wrapToolError(tool string, err error) error {
	var te *capability.ToolError
	if errors.As(err, &te) {
		if te.Tool == "" {
			cp := *te
			cp.Tool = tool
			return &cp
		}
		return te
	}
	code := capability.ErrExecute
	if errors.Is(err, context.DeadlineExceeded) {
		code = capability.ErrTimeout
	}
	return &capability.ToolError{Code: code, Tool: tool, Message: err.Error(), Inner: err}
}

// IsToolError reports whether err is or wraps a structured *capability.ToolError.
func IsToolError(err error) bool {
	var te *capability.ToolError
	return errors.As(err, &te)
}

// IsRetryable reports whether err is a retryable ToolError or deadline exceeded.
func IsRetryable(err error) bool {
	var te *capability.ToolError
	if errors.As(err, &te) {
		return te.Retryable()
	}
	return errors.Is(err, context.DeadlineExceeded)
}

// IsFatal reports a non-nil, non-retryable error.
func IsFatal(err error) bool { return err != nil && !IsRetryable(err) }

// ErrorCodeOf returns the structured ErrorCode of err, or ErrExecute for untyped errors.
func ErrorCodeOf(err error) capability.ErrorCode {
	if err == nil {
		return ""
	}
	var te *capability.ToolError
	if errors.As(err, &te) {
		return te.Code
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return capability.ErrTimeout
	}
	return capability.ErrExecute
}

// SuggestionOf returns the recovery suggestion attached to a ToolError, if any.
func SuggestionOf(err error) string {
	var te *capability.ToolError
	if errors.As(err, &te) {
		return te.Suggestion
	}
	return ""
}
