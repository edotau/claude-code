package codegraph_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/tools/codegraph"
)

func BenchmarkSyncUnchangedFiles(b *testing.B) {
	root := b.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/bench\n\ngo 1.26\n"), 0600); err != nil {
		b.Fatal(err)
	}
	for i := range 100 {
		name := filepath.Join(root, fmt.Sprintf("file%03d.go", i))
		source := fmt.Sprintf("package bench\nfunc Value%d() int { return %d }\n", i, i)
		if err := os.WriteFile(name, []byte(source), 0600); err != nil {
			b.Fatal(err)
		}
	}
	idx, err := codegraph.OpenMemory(b.Context(), root)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = idx.Close() }()
	opts := codegraph.SyncOptions{SyntaxOnly: true, NoHistory: true}
	if _, err := idx.Sync(b.Context(), opts); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		report, err := idx.Sync(b.Context(), opts)
		if err != nil || report.ParsedFiles != 0 {
			b.Fatalf("sync=%+v err=%v", report, err)
		}
	}
}
