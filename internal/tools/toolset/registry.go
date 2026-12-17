package toolset

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/capability"
)

// CallFunc is the low-level invocation function wrapped by toolset middleware.
type CallFunc func(ctx context.Context, name string, args map[string]any) (map[string]any, error)

// Middleware wraps a CallFunc to add timeouts, retries, caching, or observability.
type Middleware func(next CallFunc) CallFunc

// RegistryOption configures a Registry at construction time.
type RegistryOption func(*Registry)

// WithTimeout bounds every CallTool execution unless the caller's context already has an earlier deadline.
func WithTimeout(d time.Duration) RegistryOption {
	return func(r *Registry) { r.timeout = d }
}

// WithMiddleware appends call middlewares executed outside-in around every tool invocation.
func WithMiddleware(mw ...Middleware) RegistryOption {
	return func(r *Registry) { r.middleware = append(r.middleware, mw...) }
}

// WithMaxConcurrentTools caps concurrent tool invocations across the registry while respecting context cancellation.
func WithMaxConcurrentTools(n int) RegistryOption {
	return func(r *Registry) {
		if n > 0 {
			r.sem = make(chan struct{}, n)
		}
	}
}

// WithToolCaching enables bounded TTL result caching for read-only, idempotent tools.
func WithToolCaching(ttl time.Duration, maxEntries int) RegistryOption {
	return func(r *Registry) {
		if ttl <= 0 {
			return
		}
		if maxEntries <= 0 {
			maxEntries = 128
		}
		r.cache = newToolCache(ttl, maxEntries)
	}
}

// WithTools pre-registers one or more FunctionTools when constructing a Registry.
func WithTools(tools ...capability.FunctionTool) RegistryOption {
	return func(r *Registry) {
		for _, tool := range tools {
			_ = r.Register(tool)
		}
	}
}

// Registry is a thread-safe catalog of callable FunctionTools implementing capability.ToolInvoker.
type Registry struct {
	mu         sync.RWMutex
	tools      map[string]capability.FunctionTool
	loaders    map[string]*lazyToolEntry
	timeout    time.Duration
	sem        chan struct{}
	cache      *toolCache
	middleware []Middleware
}

type lazyToolEntry struct {
	spec   capability.ToolSpec
	loader func() (capability.FunctionTool, error)
	mu     sync.Mutex
	tool   capability.FunctionTool
}

// NewRegistry builds an empty tool registry with optional timeout, concurrency cap, caching, and middleware.
func NewRegistry(opts ...RegistryOption) *Registry {
	r := &Registry{
		tools:   make(map[string]capability.FunctionTool),
		loaders: make(map[string]*lazyToolEntry),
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
	r.loaders[name] = &lazyToolEntry{spec: spec, loader: loader}
	return nil
}

// RegisterAll registers every provided tool in order, stopping at the first error.
func (r *Registry) RegisterAll(tools ...capability.FunctionTool) error {
	for _, tool := range tools {
		if err := r.Register(tool); err != nil {
			return err
		}
	}
	return nil
}

// Spec returns the registered ToolSpec by name without triggering lazy loaders.
func (r *Registry) Spec(name string) (capability.ToolSpec, bool) {
	name = strings.TrimSpace(name)
	r.mu.RLock()
	defer r.mu.RUnlock()
	if tool, ok := r.tools[name]; ok {
		spec := tool.Spec()
		if spec.Name == "" {
			spec.Name = name
		}
		return spec, true
	}
	if entry, ok := r.loaders[name]; ok {
		return entry.spec, true
	}
	return capability.ToolSpec{}, false
}

// ClearCache drops all cached tool results if result caching is enabled.
func (r *Registry) ClearCache() {
	if r.cache != nil {
		r.cache.clear()
	}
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
	name = strings.TrimSpace(name)
	tool, err := r.resolveTool(name, r.lookupTool(name))
	return tool, err == nil && tool != nil
}

type registryTool struct {
	tool capability.FunctionTool
	lazy *lazyToolEntry
	spec capability.ToolSpec
}

func (r *Registry) lookupTool(name string) registryTool {
	r.mu.RLock()
	tool, entry := r.tools[name], r.loaders[name]
	r.mu.RUnlock()
	found := registryTool{tool: tool, lazy: entry}
	if tool != nil {
		found.spec = tool.Spec()
		if found.spec.Name == "" {
			found.spec.Name = name
		}
	} else if entry != nil {
		found.spec = entry.spec
	}
	return found
}

func (r *Registry) resolveTool(name string, found registryTool) (capability.FunctionTool, error) {
	if found.tool != nil || found.lazy == nil {
		return found.tool, nil
	}
	entry := found.lazy
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.tool != nil {
		return entry.tool, nil
	}
	tool, err := entry.loader()
	if err != nil {
		return nil, wrapToolError(name, err)
	}
	if tool == nil {
		return nil, &capability.ToolError{Code: capability.ErrUnavailable, Tool: name, Message: "lazy loader returned nil tool"}
	}
	entry.tool = tool
	r.mu.Lock()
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

type retryAllowedKey struct{}

func withSpecRetryAllowed(ctx context.Context, allowed bool) context.Context {
	return context.WithValue(ctx, retryAllowedKey{}, allowed)
}

func specRetryAllowed(ctx context.Context) bool {
	allowed, ok := ctx.Value(retryAllowedKey{}).(bool)
	return !ok || allowed
}

func isRetryEligibleSpec(spec capability.ToolSpec) bool {
	return spec.Idempotent && (spec.Access == capability.AccessRead || spec.Access == capability.AccessNetwork)
}

// CallTool resolves name, applies configured timeout and middleware, and normalizes errors into *capability.ToolError.
func (r *Registry) CallTool(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
	if r.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.timeout)
		defer cancel()
	}
	trimmed := strings.TrimSpace(name)
	found := r.lookupTool(trimmed)
	if len(r.middleware) == 0 {
		return r.invokeSpec(ctx, name, trimmed, found, args)
	}
	ctx = withSpecRetryAllowed(ctx, isRetryEligibleSpec(found.spec))
	var call CallFunc = func(c context.Context, n string, a map[string]any) (map[string]any, error) {
		if n == name {
			return r.invokeSpec(c, n, trimmed, found, a)
		}
		t := strings.TrimSpace(n)
		return r.invokeSpec(c, n, t, r.lookupTool(t), a)
	}
	for _, wrap := range slices.Backward(r.middleware) {
		if wrap != nil {
			call = wrap(call)
		}
	}
	return call(ctx, name, args)
}

func (r *Registry) invokeSpec(
	ctx context.Context, name, trimmed string, found registryTool, args map[string]any,
) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, wrapToolError(name, err)
	}
	cacheable := r.cache != nil && found.spec.Idempotent && found.spec.Cacheable
	var buf [256]byte
	var cacheKey []byte
	if cacheable {
		if k, ok := buildCacheKey(buf[:0], trimmed, args); ok {
			cacheKey = k
			if hit, found := r.cache.get(cacheKey); found {
				return hit, nil
			}
		} else {
			cacheable = false
		}
	}
	tool, err := r.resolveTool(trimmed, found)
	if err != nil {
		return nil, err
	}
	if tool == nil {
		return nil, notFoundError(name)
	}
	if r.sem != nil {
		select {
		case r.sem <- struct{}{}:
			defer func() { <-r.sem }()
		case <-ctx.Done():
			return nil, wrapToolError(name, ctx.Err())
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, wrapToolError(name, err)
	}
	out, err := tool.Call(ctx, args)
	if err != nil {
		return nil, wrapToolError(name, err)
	}
	if cacheable {
		r.cache.put(cacheKey, out)
	}
	return out, nil
}

func notFoundError(name string) error {
	return &capability.ToolError{
		Code:       capability.ErrNotFound,
		Tool:       name,
		Message:    fmt.Sprintf("tool %q not found in registry", name),
		Suggestion: "check registered tools via Registry.List()",
	}
}

// WithConcurrencyLimit returns middleware capping concurrent calls across wrapped invocations.
func WithConcurrencyLimit(n int) Middleware {
	if n <= 0 {
		return func(next CallFunc) CallFunc { return next }
	}
	sem := make(chan struct{}, n)
	return func(next CallFunc) CallFunc {
		return func(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return nil, wrapToolError(name, ctx.Err())
			}
			if err := ctx.Err(); err != nil {
				return nil, wrapToolError(name, err)
			}
			return next(ctx, name, args)
		}
	}
}

type cachedToolResult struct {
	value     map[string]any
	expiresAt time.Time
}

type toolCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	maxSize int
	entries map[string]cachedToolResult
	order   []cacheSlot
	head    int
}

type cacheSlot struct {
	key string
	exp time.Time
}

func newToolCache(ttl time.Duration, maxSize int) *toolCache {
	return &toolCache{ttl: ttl, maxSize: maxSize, entries: make(map[string]cachedToolResult, maxSize)}
}

func (c *toolCache) get(key []byte) (map[string]any, bool) {
	now := time.Now()
	c.mu.Lock()
	ent, ok := c.entries[string(key)]
	if ok && now.After(ent.expiresAt) {
		delete(c.entries, string(key))
		ok = false
	}
	c.mu.Unlock()
	if !ok {
		return nil, false
	}
	return cloneMap(ent.value), true
}

func (c *toolCache) put(key []byte, val map[string]any) {
	cached := cloneMap(val)
	storedKey := string(key)
	now := time.Now()
	exp := now.Add(c.ttl)
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[storedKey]; !exists && len(c.entries) >= c.maxSize {
		c.evictOneLocked()
	}
	c.entries[storedKey] = cachedToolResult{value: cached, expiresAt: exp}
	c.order = append(c.order, cacheSlot{key: storedKey, exp: exp})
	if len(c.order)-c.head > 4*c.maxSize+16 {
		c.compactLocked()
	}
}

func (c *toolCache) evictOneLocked() {
	for c.head < len(c.order) {
		slot := c.order[c.head]
		c.order[c.head] = cacheSlot{}
		c.head++
		if ent, ok := c.entries[slot.key]; ok && ent.expiresAt.Equal(slot.exp) {
			delete(c.entries, slot.key)
			break
		}
	}
	if c.head == len(c.order) {
		c.order, c.head = c.order[:0], 0
	}
}

func (c *toolCache) compactLocked() {
	live := c.order[:0]
	for _, slot := range c.order[c.head:] {
		if ent, ok := c.entries[slot.key]; ok && ent.expiresAt.Equal(slot.exp) {
			live = append(live, slot)
		}
	}
	clear(c.order[len(live):])
	c.order, c.head = live, 0
}

func (c *toolCache) clear() {
	c.mu.Lock()
	clear(c.entries)
	clear(c.order)
	c.order, c.head = c.order[:0], 0
	c.mu.Unlock()
}

func buildCacheKey(buf []byte, name string, args map[string]any) ([]byte, bool) {
	buf = append(append(buf, name...), 0)
	if len(args) == 0 {
		return append(buf, "{}"...), true
	}
	if k, handled, ok := buildPrimitiveCacheKey(buf, args); handled {
		return k, ok
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, false
	}
	return append(buf, raw...), true
}

func buildPrimitiveCacheKey(buf []byte, args map[string]any) (key []byte, handled, ok bool) {
	if len(args) > 8 {
		return nil, false, false
	}
	var keyBuf [8]string
	keys := keyBuf[:0]
	for k := range args {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	buf = append(buf, '{')
	for i, k := range keys {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = strconv.AppendQuote(buf, k)
		buf = append(buf, ':')
		var h, valid bool
		buf, h, valid = appendPrimitiveVal(buf, args[k])
		if !h {
			return nil, false, false
		}
		if !valid {
			return nil, true, false
		}
	}
	return append(buf, '}'), true, true
}

func appendPrimitiveVal(buf []byte, v any) (out []byte, handled, ok bool) {
	switch x := v.(type) {
	case nil:
		buf = append(buf, "null"...)
	case bool:
		buf = strconv.AppendBool(buf, x)
	case string:
		buf = strconv.AppendQuote(buf, x)
	case int:
		buf = strconv.AppendInt(buf, int64(x), 10)
	case int64:
		buf = strconv.AppendInt(buf, x, 10)
	case uint64:
		buf = strconv.AppendUint(buf, x, 10)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, true, false
		}
		buf = strconv.AppendFloat(buf, x, 'g', -1, 64)
	default:
		return nil, false, false
	}
	return buf, true, true
}

func cloneMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = cloneValue(v)
	}
	return dst
}

func cloneValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return cloneMap(x)
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = cloneValue(item)
		}
		return out
	default:
		return v
	}
}

// WithRetry retries calls that return a retryable ToolError using exponential backoff while respecting ctx.
func WithRetry(maxAttempts int, baseDelay time.Duration) Middleware {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	return func(next CallFunc) CallFunc {
		return func(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
			var lastErr error
			for attempt := 0; attempt < maxAttempts; attempt++ {
				if err := ctx.Err(); err != nil {
					return nil, wrapToolError(name, err)
				}
				out, err := next(ctx, name, args)
				if err == nil || !specRetryAllowed(ctx) || !IsRetryable(err) || attempt+1 >= maxAttempts {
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
	if te, ok := errors.AsType[*capability.ToolError](err); ok {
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
	if te, ok := errors.AsType[*capability.ToolError](err); ok {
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
	if te, ok := errors.AsType[*capability.ToolError](err); ok {
		return te.Code
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return capability.ErrTimeout
	}
	return capability.ErrExecute
}

// SuggestionOf returns the recovery suggestion attached to a ToolError, if any.
func SuggestionOf(err error) string {
	if te, ok := errors.AsType[*capability.ToolError](err); ok {
		return te.Suggestion
	}
	return ""
}
