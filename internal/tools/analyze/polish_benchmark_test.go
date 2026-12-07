package analyze

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sampleGoSource(messy bool) []byte {
	var b strings.Builder
	b.WriteString("package bench\n\nimport \"strings\"\n\n")
	for i := range 20 {
		if messy {
			fmt.Fprintf(&b, "func   Fn%d( s string )string{\nif len(s)>0{\nreturn strings.TrimSpace(s)\n}\nreturn \"\"\n}\n", i)
		} else {
			fmt.Fprintf(&b, "func Fn%d(s string) string {\n\tif len(s) > 0 {\n\t\treturn strings.TrimSpace(s)\n\t}\n\treturn \"\"\n}\n", i)
		}
	}
	return []byte(b.String())
}

func BenchmarkPolishGoClean(b *testing.B) {
	dir := b.TempDir()
	f := filepath.Join(dir, "clean.go")
	if err := os.WriteFile(f, sampleGoSource(false), 0o644); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res := PolishFiles(ctx, []string{f})
		if len(res.Format.Failures) != 0 || len(res.Findings) != 0 {
			b.Fatalf("unexpected result: %+v", res)
		}
	}
}

func BenchmarkPolishGoMessy(b *testing.B) {
	dir := b.TempDir()
	f := filepath.Join(dir, "messy.go")
	messy := sampleGoSource(true)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		b.StopTimer()
		if err := os.WriteFile(f, messy, 0o644); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		res := PolishFiles(ctx, []string{f})
		if len(res.Format.Formatted) != 1 {
			b.Fatalf("expected 1 formatted, got %+v", res)
		}
	}
}

func BenchmarkLintGoFile(b *testing.B) {
	dir := b.TempDir()
	f := filepath.Join(dir, "sample.go")
	if err := os.WriteFile(f, sampleGoSource(false), 0o644); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if got := LintFiles(ctx, []string{f}); len(got) != 0 {
			b.Fatalf("unexpected findings: %+v", got)
		}
	}
}

func BenchmarkPolishBatch10Go(b *testing.B) {
	dir := b.TempDir()
	files := make([]string, 10)
	clean := sampleGoSource(false)
	for i := range files {
		files[i] = filepath.Join(dir, fmt.Sprintf("f%d.go", i))
		if err := os.WriteFile(files[i], clean, 0o644); err != nil {
			b.Fatal(err)
		}
	}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res := PolishFiles(ctx, files)
		if len(res.Format.Failures) != 0 || len(res.Findings) != 0 {
			b.Fatalf("unexpected result: %+v", res)
		}
	}
}

func BenchmarkLintJSONFile(b *testing.B) {
	dir := b.TempDir()
	f := filepath.Join(dir, "cfg.json")
	if err := os.WriteFile(f, []byte(`{"schema":1,"items":["a","b","c"],"nested":{"ok":true}}`), 0o644); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if got := LintFiles(ctx, []string{f}); len(got) != 0 {
			b.Fatalf("unexpected findings: %+v", got)
		}
	}
}
