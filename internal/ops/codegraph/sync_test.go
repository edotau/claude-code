package codegraph

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/memo"
)

func initDemoRepo(t *testing.T) string {
	t.Helper()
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
	return root
}

func TestSyncAndRecallRepoScopedCodegraphNote(t *testing.T) {
	root := initDemoRepo(t)
	stateDir := t.TempDir()
	memDir := filepath.Join(t.TempDir(), "memory")
	dbPath := filepath.Join(stateDir, "memory", "memory.db")
	opts := Options{StateDir: stateDir, MemoryDir: memDir, DBPath: dbPath}

	res, err := Sync(context.Background(), opts, root)
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if !res.Changed || !res.Indexed || res.Files == 0 || !strings.HasPrefix(res.NotePath, "codegraph/") {
		t.Fatalf("unexpected SyncResult: %+v", res)
	}
	if res2, err := Sync(context.Background(), opts, root); err != nil || res2.Changed || res2.Indexed {
		t.Fatalf("expected unchanged second sync, got (%+v, %v)", res2, err)
	}
	store, err := bank.OpenReadOnly(memDir, dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = store.Close() }()
	rec, err := store.Recall(context.Background(), memo.RecallRequest{
		Query: "codegraph architecture packages", Repo: res.Repo, Limit: 5,
	})
	if err != nil || len(rec.Hits) == 0 || rec.Hits[0].Path != res.NotePath {
		t.Fatalf("expected %q in recall hits, got (%+v, %v)", res.NotePath, rec.Hits, err)
	}
	if gh, err := Lookup(context.Background(), stateDir, root, "ComputeSum", nil, 5); err != nil || len(gh) == 0 || gh[0].Name != "ComputeSum" {
		t.Fatalf("expected ComputeSum graph hit (sync=%+v), got (%+v, %v)", res, gh, err)
	}
}
