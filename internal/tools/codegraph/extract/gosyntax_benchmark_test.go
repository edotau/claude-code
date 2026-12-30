package extract_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/tools/codegraph/extract"
)

// BenchmarkGoExtractorPackage100 measures syntax extraction across a 100-file Go package sharing one GoExtractor.
func BenchmarkGoExtractorPackage100(b *testing.B) {
	root := b.TempDir()
	const n = 100
	rels := make([]string, n)
	srcs := make([][]byte, n)
	for i := range n {
		rels[i] = fmt.Sprintf("pkg/file%03d.go", i)
		next := (i + 1) % n
		srcs[i] = fmt.Appendf(nil, "package pkg\n\nfunc Value%d() int { return Value%d() + %d }\n", i, next, i)
		full := filepath.Join(root, filepath.FromSlash(rels[i]))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(full, srcs[i], 0o600); err != nil {
			b.Fatal(err)
		}
	}
	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ext := extract.NewGoExtractor()
		for i := range n {
			facts, err := ext.Extract(ctx, root, rels[i], "example.test/bench", srcs[i])
			if err != nil || len(facts.Symbols) == 0 {
				b.Fatalf("extract %s: %+v %v", rels[i], facts, err)
			}
		}
	}
}
