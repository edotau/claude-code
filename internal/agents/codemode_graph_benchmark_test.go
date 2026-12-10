package agents

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func BenchmarkCodemodeSliceCold(b *testing.B) {
	root, err := os.Getwd()
	if err != nil {
		b.Fatal(err)
	}
	root = filepath.Clean(filepath.Join(root, "..", ".."))
	args := mcpGraphSliceArgs{
		Root:    root,
		Targets: []string{"internal/agents/codemode_graph.go:1-40"},
	}
	ctx := context.Background()
	if _, err := execCodemodeSlice(ctx, args); err != nil {
		b.Skipf("codegraph index unavailable: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		defaultCodemodeSliceCache.mu.Lock()
		clear(defaultCodemodeSliceCache.entries)
		defaultCodemodeSliceCache.mu.Unlock()
		res, err := execCodemodeSlice(ctx, args)
		if err != nil || len(res.Slices) == 0 {
			b.Fatalf("cold slice failed: err=%v slices=%d", err, len(res.Slices))
		}
	}
}

func BenchmarkCodemodeSliceCached(b *testing.B) {
	root, err := os.Getwd()
	if err != nil {
		b.Fatal(err)
	}
	root = filepath.Clean(filepath.Join(root, "..", ".."))
	args := mcpGraphSliceArgs{
		Root:    root,
		Targets: []string{"internal/agents/codemode_graph.go:1-40"},
	}
	ctx := context.Background()
	if _, err := execCodemodeSlice(ctx, args); err != nil {
		b.Skipf("codegraph index unavailable: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		res, err := execCodemodeSlice(ctx, args)
		if err != nil || len(res.Slices) == 0 {
			b.Fatalf("cached slice failed: err=%v slices=%d", err, len(res.Slices))
		}
	}
}
