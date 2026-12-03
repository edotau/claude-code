package codegraph

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func writeTestFile(t *testing.T, root, rel, body string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func openTestGraph(t *testing.T, root string) *Graph {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	g, err := Open(context.Background(), root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = g.Close() })
	return g
}

func mustSync(t *testing.T, g *Graph, wantParsed, wantDeleted int) {
	t.Helper()
	st, err := g.Sync(context.Background())
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if st.ParsedFiles != wantParsed || st.DeletedFiles != wantDeleted {
		t.Fatalf("Sync = %+v, want Parsed=%d Deleted=%d", st, wantParsed, wantDeleted)
	}
}

func TestSyncIncremental(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "go.mod", "module example.com/demo\n\ngo 1.24\n")
	writeTestFile(t, root, "pkg/a/a.go", "package a\nfunc Alpha() {}\n")
	writeTestFile(t, root, "pkg/b/b.go", "package b\nimport \"example.com/demo/pkg/a\"\nfunc Beta() { a.Alpha() }\n")

	g := openTestGraph(t, root)
	mustSync(t, g, 3, 0)
	mustSync(t, g, 0, 0)

	writeTestFile(t, root, "pkg/a/a.go", "package a\nfunc Alpha() {}\nfunc Gamma() {}\n")
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(filepath.Join(root, "pkg/a/a.go"), future, future)
	if err := os.Remove(filepath.Join(root, "pkg/b/b.go")); err != nil {
		t.Fatal(err)
	}

	mustSync(t, g, 1, 1)
	contracts, err := g.SubtreeContracts(context.Background(), []string{"pkg/a/a.go"})
	if err != nil {
		t.Fatalf("SubtreeContracts: %v", err)
	}
	if len(contracts) != 1 || !slices.Contains(contracts[0].Interface, "[pkg/a/a.go:Gamma]") {
		t.Fatalf("expected updated symbol Gamma and zero deleted importers, got %+v", contracts)
	}
}

func TestSubtreeContracts(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "go.mod", "module example.com/demo\n\ngo 1.24\n")
	writeTestFile(t, root, "pkg/a/a.go", `package a
import fs "os"
type Widget struct{}
func Save(p string) error { return fs.WriteFile(p, nil, 0o644) }
`)
	writeTestFile(t, root, "pkg/a/a_test.go", "package a\nimport \"os\"\nfunc TestX() { _ = os.Remove(\"x\") }\n")
	writeTestFile(t, root, "pkg/b/b.go", "package b\nimport \"example.com/demo/pkg/a\"\nfunc Use() { _ = a.Save(\"x\") }\n")

	g := openTestGraph(t, root)
	ctx := context.Background()
	if _, err := g.Sync(ctx); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	got, err := g.SubtreeContracts(ctx, []string{"pkg/a/a.go", "pkg/a/a_test.go"})
	if err != nil {
		t.Fatalf("SubtreeContracts: %v", err)
	}
	if len(got) != 2 || got[0].Path != "pkg/a" {
		t.Fatalf("got %+v, want 2 contracts starting with pkg/a", got)
	}
	for _, want := range []string{"[pkg/a/a.go:Save]", "[pkg/a/a.go:Widget]"} {
		if !slices.Contains(got[0].Interface, want) {
			t.Errorf("Interface = %v, missing %q", got[0].Interface, want)
		}
	}
	wantEff := "[pkg/a/a.go:Save] calls os.WriteFile"
	if !slices.Equal(got[0].SideEffects, []string{wantEff}) {
		t.Errorf("SideEffects = %v, want [%q]", got[0].SideEffects, wantEff)
	}
	if got[1].Path != "pkg/b" || !strings.Contains(got[1].Summary, "example.com/demo/pkg/a") {
		t.Errorf("importer contract = %+v, want pkg/b importing pkg/a", got[1])
	}
}

func TestTallyCochangeSkipsMassCommits(t *testing.T) {
	lines := []string{"---"}
	for i := range cochangeMaxFiles + 5 {
		lines = append(lines, fmt.Sprintf("f%02d.go", i))
	}
	lines = append(lines, "---", "a.go", "b.go", "---", "a.go", "b.go")
	counts := tallyCochange(lines)
	if len(counts) != 1 || counts[cochangePair{a: "a.go", b: "b.go"}] != 2 {
		t.Fatalf("counts = %+v, want only {a.go,b.go}:2", counts)
	}
}

func BenchmarkCodegraphSyncWarm(b *testing.B) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		b.Fatal(err)
	}
	b.Setenv("CLAUDE_CONFIG_DIR", b.TempDir())
	ctx := context.Background()
	g, err := Open(ctx, root)
	if err != nil {
		b.Fatal(err)
	}
	defer g.Close()
	if _, err := g.Sync(ctx); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for range b.N {
		if _, err := g.Sync(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
