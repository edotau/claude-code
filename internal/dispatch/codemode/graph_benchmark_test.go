package codemode

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func BenchmarkSliceCold(b *testing.B) {
	root, err := os.Getwd()
	if err != nil {
		b.Fatal(err)
	}
	root = filepath.Clean(filepath.Join(root, "..", "..", ".."))
	args := mcpGraphSliceArgs{
		Root:    root,
		Targets: []string{"internal/dispatch/codemode/graph.go:1-40"},
	}
	ctx := context.Background()
	if _, err := execSlice(ctx, args); err != nil {
		b.Skipf("codegraph index unavailable: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		defaultSliceCache.mu.Lock()
		clear(defaultSliceCache.entries)
		defaultSliceCache.mu.Unlock()
		res, err := execSlice(ctx, args)
		if err != nil || len(res.Slices) == 0 {
			b.Fatalf("cold slice failed: err=%v slices=%d", err, len(res.Slices))
		}
	}
}

func BenchmarkSliceCached(b *testing.B) {
	root, err := os.Getwd()
	if err != nil {
		b.Fatal(err)
	}
	root = filepath.Clean(filepath.Join(root, "..", "..", ".."))
	args := mcpGraphSliceArgs{
		Root:    root,
		Targets: []string{"internal/dispatch/codemode/graph.go:1-40"},
	}
	ctx := context.Background()
	if _, err := execSlice(ctx, args); err != nil {
		b.Skipf("codegraph index unavailable: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		res, err := execSlice(ctx, args)
		if err != nil || len(res.Slices) == 0 {
			b.Fatalf("cached slice failed: err=%v slices=%d", err, len(res.Slices))
		}
	}
}
