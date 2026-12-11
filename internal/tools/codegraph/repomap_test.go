package codegraph_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/tools/codegraph"
)

func TestRenderRepoMapAndLookup(t *testing.T) {
	root := t.TempDir()
	cmd := exec.Command("git", "init", "-b", "main")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/demo\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pkgDir := filepath.Join(root, "pkg", "calc")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	src := "package calc\n\n// ComputeSum adds two numbers.\nfunc ComputeSum(a, b int) int { return a + b }\n"
	if err := os.WriteFile(filepath.Join(pkgDir, "sum.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	res, err := codegraph.RenderRepoMap(context.Background(), stateDir, filepath.Join(t.TempDir(), "memory"), root)
	if err != nil || res.Files == 0 || !strings.HasPrefix(res.NotePath, "codegraph/") || len(res.Content) == 0 {
		t.Fatalf("RenderRepoMap = (%+v, %v)", res, err)
	}
	if gh, err := codegraph.Lookup(context.Background(), stateDir, root, "ComputeSum", nil, 5); err != nil || len(gh) == 0 || gh[0].Name != "ComputeSum" {
		t.Fatalf("Lookup(ComputeSum) = (%+v, %v)", gh, err)
	}
}
