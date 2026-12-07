package extract_test

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/tools/codegraph/extract"
)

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
