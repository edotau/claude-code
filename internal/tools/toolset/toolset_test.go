package toolset

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/route"
)

// TestLoadMergesOverlayAndClonesDefaults checks defaults loading, defensive cloning, and overlay operations.
func TestLoadMergesOverlayAndClonesDefaults(t *testing.T) {
	if set, err := Load(DefaultCapabilities(), nil); err != nil || set.Schema != Schema || len(set.Items) == 0 {
		t.Fatalf("Load(DefaultCapabilities, nil) = (%+v, %v)", set, err)
	}
	defaults := []capability.Capability{
		{ID: "cli:a", Kind: capability.KindCLI, Access: capability.AccessRead, Enabled: true},
		{ID: "mcp:b", Kind: capability.KindMCP, Args: []string{"orig"}, Transport: capability.TransportStdio, Access: capability.AccessNetwork},
		{ID: "cli:drop", Kind: capability.KindCLI, Access: capability.AccessRead, Enabled: true},
	}
	overlay := []byte(`{
		"schema": 1,
		"capabilities": {
			"cli:a": {"kind": "cli", "command": "tool-a", "access": "read"},
			"mcp:b": {"enabled": true},
			"cli:drop": null
		},
		"items": [
			{"id": "cli:added", "kind": "cli", "access": "exec"}
		]
	}`)
	set, err := Load(defaults, overlay)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	defaults[1].Args[0] = "mutated"

	gotIDs := make([]string, len(set.Items))
	for i, item := range set.Items {
		gotIDs[i] = item.ID
	}
	if !slices.Equal(gotIDs, []string{"cli:a", "mcp:b", "cli:added"}) {
		t.Fatalf("item order = %v, want [cli:a mcp:b cli:added]", gotIDs)
	}
	if row, _ := set.ByID("cli:a"); row.Command != "tool-a" || !row.Enabled {
		t.Fatalf("replaced cli:a = %+v", row)
	}
	if row, _ := set.ByID("mcp:b"); !row.Enabled || !slices.Equal(row.Args, []string{"orig"}) {
		t.Fatalf("toggled mcp:b = %+v", row)
	}
}

// TestLoadRejectsInvalidInputs verifies strict schema, field, duplicate, and enum validation.
func TestLoadRejectsInvalidInputs(t *testing.T) {
	base := []capability.Capability{
		{ID: "cli:a", Kind: capability.KindCLI, Access: capability.AccessRead, Enabled: true},
	}
	badOverlays := []struct {
		name string
		json string
	}{
		{"wrong schema", `{"schema": 9}`},
		{"unknown top field", `{"unknown": true}`},
		{"trailing data", `{}{}`},
		{"toggle missing id", `{"capabilities": {"cli:missing": {"enabled": true}}}`},
		{"partial row without kind", `{"capabilities": {"cli:a": {"enabled": true, "summary": "x"}}}`},
		{"duplicate id across forms", `{"capabilities": {"cli:a": null}, "items": [{"id": "cli:a", "enabled": false}]}`},
		{"mismatched key and id", `{"capabilities": {"cli:a": {"id": "cli:b", "kind": "cli", "access": "read"}}}`},
		{"invalid kind", `{"capabilities": {"cli:a": {"kind": "bogus", "access": "read"}}}`},
	}
	for _, tc := range badOverlays {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Load(base, []byte(tc.json)); err == nil {
				t.Fatalf("Load(%s) succeeded, want error", tc.name)
			}
		})
	}
	if _, err := Load([]capability.Capability{base[0], base[0]}, nil); err == nil {
		t.Fatal("Load accepted duplicate default ids")
	}
}

// TestFilterByAgentAndRunner verifies Filter applies enabled, agent, and runner constraints in order.
func TestFilterByAgentAndRunner(t *testing.T) {
	set, err := Load([]capability.Capability{
		{ID: "cli:claude", Kind: capability.KindCLI, Agents: []route.AgentID{route.AgentClaude}, Access: capability.AccessRead, Enabled: true},
		{ID: "mcp:all", Kind: capability.KindMCP, Access: capability.AccessRead, Enabled: true},
		{ID: "cli:off", Kind: capability.KindCLI, Access: capability.AccessRead, Enabled: false},
	}, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := Filter(set, route.AgentClaude, route.RunnerCLI); len(got) != 2 || got[0].ID != "cli:claude" || got[1].ID != "mcp:all" {
		t.Fatalf("Filter(claude, cli) = %+v", got)
	}
	if got := Filter(set, route.AgentGemini, route.RunnerCLI); len(got) != 1 || got[0].ID != "mcp:all" {
		t.Fatalf("Filter(gemini, cli) = %+v", got)
	}
	if got := Filter(set, route.AgentClaude, route.RunnerPi); len(got) != 1 || got[0].ID != "cli:claude" {
		t.Fatalf("Filter(claude, pi) = %+v", got)
	}
}

func TestRegistryCallRetryAndErrors(t *testing.T) {
	attempts := 0
	tool := NewFuncTool(
		capability.ToolSpec{Name: "demo.echo", Description: "echo", Access: capability.AccessRead, Idempotent: true},
		func(_ context.Context, in struct {
			Query string `json:"query"`
		}) (map[string]any, error) {
			attempts++
			if attempts == 1 {
				return nil, &capability.ToolError{Code: capability.ErrRateLimit, Message: "slow down", Suggestion: "retry"}
			}
			return map[string]any{"echo": in.Query}, nil
		},
	)
	reg := NewRegistry(WithTimeout(time.Second), WithMiddleware(WithRetry(2, time.Millisecond)))
	if err := reg.Register(tool); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := reg.Register(tool); ErrorCodeOf(err) != capability.ErrInvalidArgs {
		t.Fatalf("duplicate Register err = %v, want ErrInvalidArgs", err)
	}
	out, err := reg.CallTool(context.Background(), "demo.echo", map[string]any{"query": "hi"})
	if err != nil || out["echo"] != "hi" || attempts != 2 {
		t.Fatalf("CallTool = (%v, %v) attempts=%d", out, err, attempts)
	}
	if _, err := reg.CallTool(context.Background(), "missing", nil); ErrorCodeOf(err) != capability.ErrNotFound || !IsFatal(err) {
		t.Fatalf("missing tool err = %v, want fatal ErrNotFound", err)
	}
	if got := reg.Names(); !slices.Equal(got, []string{"demo.echo"}) {
		t.Fatalf("Names = %v", got)
	}
}

func TestRegistryLazyLoader(t *testing.T) {
	reg := NewRegistry()
	var loads atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	spec := capability.ToolSpec{Name: "demo.lazy", Access: capability.AccessRead, Idempotent: true}
	if err := reg.RegisterLazy(spec, func() (capability.FunctionTool, error) {
		if loads.Add(1) == 1 {
			close(entered)
			<-release
		}
		return NewFuncTool(spec, func(_ context.Context, _ struct{}) (map[string]any, error) {
			return map[string]any{"ok": true}, nil
		}), nil
	}); err != nil {
		t.Fatalf("RegisterLazy: %v", err)
	}
	if got, ok := reg.Spec("demo.lazy"); !ok || got.Name != "demo.lazy" || len(reg.List()) != 1 || loads.Load() != 0 {
		t.Fatalf("Spec/List triggered lazy loader: ok=%v loads=%d", ok, loads.Load())
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if out, err := reg.CallTool(context.Background(), "demo.lazy", nil); err != nil || out["ok"] != true {
				t.Errorf("CallTool(demo.lazy) = (%v, %v)", out, err)
			}
		}()
	}
	<-entered
	close(release)
	wg.Wait()
	if loads.Load() != 1 {
		t.Fatalf("concurrent lazy loads = %d, want 1", loads.Load())
	}
	verifyRegistryCacheAndEviction(t)
	verifyRegistryConcurrencyCap(t)
}

func verifyRegistryCacheAndEviction(t *testing.T) {
	t.Helper()
	var readCalls, writeCalls atomic.Int32
	readTool := NewFuncTool(
		capability.ToolSpec{Name: "demo.read", Access: capability.AccessRead, Idempotent: true, Cacheable: true},
		func(_ context.Context, in struct {
			Q string `json:"q"`
		}) (map[string]any, error) {
			readCalls.Add(1)
			return map[string]any{"q": in.Q, "nested": map[string]any{"v": 1}}, nil
		},
	)
	statefulRead := NewFuncTool(
		capability.ToolSpec{Name: "demo.volatile", Access: capability.AccessRead, Idempotent: true, Cacheable: false},
		func(_ context.Context, _ struct{}) (map[string]any, error) {
			return map[string]any{"n": writeCalls.Add(1)}, nil
		},
	)
	reg := NewRegistry(WithToolCaching(time.Minute, 2), WithTools(readTool))
	if err := reg.RegisterAll(statefulRead); err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}
	ctx := context.Background()
	out1, err := reg.CallTool(ctx, "demo.read", map[string]any{"q": "a"})
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	out1["nested"].(map[string]any)["v"] = 999
	out2, err := reg.CallTool(ctx, "demo.read", map[string]any{"q": "a"})
	if err != nil || readCalls.Load() != 1 || out2["nested"].(map[string]any)["v"] != 1 {
		t.Fatalf("cache miss or aliasing: calls=%d out2=%v err=%v", readCalls.Load(), out2, err)
	}
	// Filling maxEntries=2 with b and c evicts the oldest entry (a).
	for _, q := range []string{"b", "c", "a"} {
		if _, err := reg.CallTool(ctx, "demo.read", map[string]any{"q": q}); err != nil {
			t.Fatalf("read %s: %v", q, err)
		}
	}
	for range 2 {
		if _, err := reg.CallTool(ctx, "demo.volatile", nil); err != nil {
			t.Fatalf("volatile read: %v", err)
		}
	}
	reg.ClearCache()
	_, err = reg.CallTool(ctx, "demo.read", map[string]any{"q": "a"})
	if err != nil || readCalls.Load() != 5 || writeCalls.Load() != 2 {
		t.Fatalf("calls=%d (want 5) volatileCalls=%d (want 2) err=%v", readCalls.Load(), writeCalls.Load(), err)
	}
}

func verifyRegistryConcurrencyCap(t *testing.T) {
	t.Helper()
	started, release := make(chan struct{}), make(chan struct{})
	var inFlight, peak atomic.Int32
	blocker := NewFuncTool(
		capability.ToolSpec{Name: "demo.block", Access: capability.AccessExec},
		func(ctx context.Context, _ struct{}) (map[string]any, error) {
			if cur := inFlight.Add(1); cur > peak.Load() {
				peak.Store(cur)
			}
			defer inFlight.Add(-1)
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-release:
				return map[string]any{"ok": true}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	)
	reg := NewRegistry(WithMaxConcurrentTools(1), WithMiddleware(WithConcurrencyLimit(1)), WithTools(blocker))
	done1 := make(chan error, 1)
	go func() {
		_, err := reg.CallTool(context.Background(), "demo.block", nil)
		done1 <- err
	}()
	<-started
	expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	_, err := reg.CallTool(expiredCtx, "demo.block", nil)
	if ErrorCodeOf(err) != capability.ErrTimeout {
		t.Fatalf("expired semaphore wait err = %v, want ErrTimeout", err)
	}
	close(release)
	if err := <-done1; err != nil || peak.Load() != 1 {
		t.Fatalf("first call err=%v peak=%d, want nil and 1", err, peak.Load())
	}
}

func BenchmarkCallTool(b *testing.B) {
	spec := capability.ToolSpec{Name: "bench.read", Access: capability.AccessRead, Idempotent: true, Cacheable: true}
	makeTool := func() capability.FunctionTool {
		return NewFuncTool(spec, func(_ context.Context, in struct {
			Key int `json:"k"`
		}) (map[string]any, error) {
			return map[string]any{"k": in.Key, "ok": true}, nil
		})
	}
	ctx := b.Context()
	b.Run("CacheHit", func(b *testing.B) {
		reg := NewRegistry(WithToolCaching(time.Minute, 64), WithTools(makeTool()))
		args := map[string]any{"k": 1}
		if _, err := reg.CallTool(ctx, spec.Name, args); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if _, err := reg.CallTool(ctx, spec.Name, args); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("CacheMiss", func(b *testing.B) {
		reg := NewRegistry(WithToolCaching(time.Minute, 64), WithTools(makeTool()))
		b.ReportAllocs()
		b.ResetTimer()
		for i := range b.N {
			if _, err := reg.CallTool(ctx, spec.Name, map[string]any{"k": i}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("LazyFirstLoad", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			reg := NewRegistry()
			if err := reg.RegisterLazy(spec, func() (capability.FunctionTool, error) { return makeTool(), nil }); err != nil {
				b.Fatal(err)
			}
			if _, err := reg.CallTool(ctx, spec.Name, map[string]any{"k": 1}); err != nil {
				b.Fatal(err)
			}
		}
	})
}
