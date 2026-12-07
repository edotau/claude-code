package toolset

import (
	"context"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/capability"
)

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
