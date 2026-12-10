package codegraph_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/tools/codegraph"
)

func buildBenchGoFile(pkg, prefix, callee string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "package %s\n\n", pkg)
	for i := range 8 {
		fmt.Fprintf(&b, "func %sFunc%d(v int) int {\n", prefix, i)
		for j := range 10 {
			fmt.Fprintf(&b, "\tv += %d\n", i+j+1)
		}
		if callee != "" && i%2 == 0 {
			fmt.Fprintf(&b, "\tv += %s(v)\n", callee)
		}
		b.WriteString("\treturn v\n}\n\n")
	}
	return b.String()
}

func BenchmarkSliceDirectFileRange(b *testing.B) {
	root := b.TempDir()
	stateDir := b.TempDir()
	pkgDir := filepath.Join(root, "pkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		b.Fatal(err)
	}
	files := map[string]string{
		"go.mod":       "module example.com/bench\n\ngo 1.24\n",
		"pkg/alpha.go": buildBenchGoFile("pkg", "Alpha", "BetaFunc0"),
		"pkg/beta.go":  buildBenchGoFile("pkg", "Beta", "GammaFunc0"),
		"pkg/gamma.go": buildBenchGoFile("pkg", "Gamma", ""),
	}
	for rel, content := range files {
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(rel)), []byte(content), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	svc := codegraph.NewService(stateDir)
	if _, err := svc.Sync(b.Context(), root, codegraph.SyncOptions{NoHistory: true}); err != nil {
		b.Fatal(err)
	}
	q := graph.Query{
		Root:    root,
		Op:      graph.OpSlice,
		Targets: []string{"pkg/alpha.go:10-40", "pkg/alpha.go:50-80"},
	}
	b.ReportAllocs()
	for b.Loop() {
		res, err := svc.Query(b.Context(), q)
		if err != nil || len(res.Slices) == 0 {
			b.Fatalf("Query slice: slices=%d err=%v", len(res.Slices), err)
		}
	}
}
