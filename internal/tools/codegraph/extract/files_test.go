package extract_test

import (
	"os"
	"path/filepath"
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
