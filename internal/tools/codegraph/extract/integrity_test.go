package extract_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/tools/codegraph/extract"
)

func writeSrc(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestReadModuleAndOrigins(t *testing.T) {
	dir := t.TempDir()
	if mod, err := extract.ReadModule(dir); err != nil || mod != "" {
		t.Fatalf("empty ReadModule = (%q, %v), want empty nil", mod, err)
	}
	writeSrc(t, filepath.Join(dir, "go.mod"), "module \"example.com/demo\"\n\ngo 1.24\n")
	mod, err := extract.ReadModule(dir)
	if err != nil || mod != "example.com/demo" {
		t.Fatalf("ReadModule = (%q, %v), want example.com/demo", mod, err)
	}
	if got := extract.OriginForImport("example.com/demo/a", mod); got != graph.OriginLocal {
		t.Errorf("local import origin = %q, want %q", got, graph.OriginLocal)
	}
	if got := extract.OriginForImport("fmt", mod); got != graph.OriginStd {
		t.Errorf("std import origin = %q, want %q", got, graph.OriginStd)
	}
	if got := extract.OriginForImport("example.org/other/pkg", mod); got != graph.OriginExternal {
		t.Errorf("external import origin = %q, want %q", got, graph.OriginExternal)
	}
}

func TestExtractors(t *testing.T) {
	ctx := context.Background()
	if got := len(extract.DefaultExtractors()); got != 4 {
		t.Fatalf("DefaultExtractors count = %d, want 4", got)
	}
	goSrc := "package pkg\nimport (\n\t\"fmt\"\n\t\"example.com/demo/sub\"\n)\n// " +
		strings.Repeat("x", 125) + "\ntype S struct{}\nfunc (s *S) Run() { fmt.Println(); sub.Do() }\n"
	facts, err := extract.NewGoExtractor().Extract(ctx, "", "pkg/a.go", "example.com/demo", []byte(goSrc))
	if err != nil || facts.Unparsed || facts.Pkg.ImportPath != "example.com/demo/pkg" {
		t.Fatalf("Go Extract = (unparsed=%v, pkg=%+v, err=%v)", facts.Unparsed, facts.Pkg, err)
	}
	if len(facts.Symbols) < 2 || len(facts.Quality) == 0 {
		t.Fatalf("Go symbols=%d quality=%d, want >=2 symbols and comment finding", len(facts.Symbols), len(facts.Quality))
	}
	if bad, err := extract.NewGoExtractor().Extract(ctx, "", "pkg/bad.go", "", []byte("package pkg\nfunc (")); err == nil || !bad.Unparsed {
		t.Errorf("invalid Go syntax = (unparsed=%v, err=%v), want unparsed error", bad.Unparsed, err)
	}
	md := "# Intro\nSee [app](internal/app.go).\n```md\n# Fenced\n```\n"
	mdFacts, err := extract.NewMarkdownExtractor().Extract(ctx, "", "docs/g.md", "", []byte(md))
	if err != nil || len(mdFacts.Symbols) != 1 || mdFacts.Symbols[0].Name != "Intro" {
		t.Fatalf("Markdown Extract = (syms=%+v, err=%v)", mdFacts.Symbols, err)
	}
	tsFacts, err := extract.NewTypeScriptExtractor().Extract(ctx, "", "web/a.ts", "", []byte("import 'pkg'\nexport function run() {}\n"))
	if err != nil || len(tsFacts.Symbols) != 1 || !tsFacts.Symbols[0].Exported {
		t.Fatalf("TypeScript Extract = (syms=%+v, err=%v)", tsFacts.Symbols, err)
	}
	pyFacts, err := extract.NewPythonExtractor().Extract(ctx, "", "py/a.py", "", []byte("import os\ndef run():\n    return 1\n"))
	if err != nil || len(pyFacts.Symbols) != 1 || !pyFacts.Symbols[0].Exported {
		t.Fatalf("Python Extract = (syms=%+v, err=%v)", pyFacts.Symbols, err)
	}
}

func TestScanImports(t *testing.T) {
	root := t.TempDir()
	writeSrc(t, filepath.Join(root, "go.mod"), "module example.com/demo\n\ngo 1.24\n")
	writeSrc(t, filepath.Join(root, "a", "a.go"), "package a\nfunc A() {}\n")
	writeSrc(t, filepath.Join(root, "b", "b.go"), "package b\nimport \"example.com/demo/a\"\nfunc B() { a.A() }\n")
	writeSrc(t, filepath.Join(root, "gen", "x.go"), "package gen\n")
	writeSrc(t, filepath.Join(root, "sub", "go.mod"), "module example.com/sub\n")
	writeSrc(t, filepath.Join(root, "sub", "s.go"), "package sub\n")

	scan, err := extract.ScanImports(context.Background(), root, []string{"gen/**"}, false)
	if err != nil || !scan.Complete || scan.Module != "example.com/demo" {
		t.Fatalf("ScanImports = (complete=%v, mod=%q, err=%v)", scan.Complete, scan.Module, err)
	}
	wantEdge := graph.PkgEdge{From: "pkg:b", To: "pkg:a", Files: 1, Sites: 1}
	if !slices.Contains(scan.PkgEdges, wantEdge) {
		t.Errorf("PkgEdges = %+v, want %+v", scan.PkgEdges, wantEdge)
	}
	for _, pkg := range scan.Packages {
		if pkg.ID == "pkg:gen" || pkg.ID == "pkg:sub" {
			t.Errorf("unexpected package %q in scan", pkg.ID)
		}
	}
	if _, err := extract.ScanImports(context.Background(), root, []string{"["}, false); err == nil {
		t.Error("expected error for invalid ignore glob")
	}
}
