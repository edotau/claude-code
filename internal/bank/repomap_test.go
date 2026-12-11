package bank_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/memo"
)

func TestWriteRepoMapPersistsAndReindexes(t *testing.T) {
	ctx := context.Background()
	memDir := filepath.Join(t.TempDir(), "memory")
	dbPath := filepath.Join(t.TempDir(), "memory.db")
	opts := bank.RepoMapOptions{MemoryDir: memDir, DBPath: dbPath}
	content := []byte("---\nname: \"codegraph-demo\"\ndescription: \"Codebase architecture map for demo\"\nmetadata:\n  schema: 1\n  type: reference\n  repo: \"demo\"\n  tags: [codegraph, architecture]\n---\n\n# Codegraph Map: demo\n\nRoot: demo\n")
	changed, indexed, err := bank.WriteRepoMap(ctx, opts, "codegraph/demo.md", content)
	if err != nil || !changed || !indexed {
		t.Fatalf("WriteRepoMap(1) = (changed=%v, indexed=%v, err=%v)", changed, indexed, err)
	}
	changed2, indexed2, err := bank.WriteRepoMap(ctx, opts, "codegraph/demo.md", content)
	if err != nil || changed2 || indexed2 {
		t.Fatalf("WriteRepoMap(2) = (changed=%v, indexed=%v, err=%v)", changed2, indexed2, err)
	}
	store, err := bank.OpenReadOnly(memDir, dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = store.Close() }()
	rec, err := store.Recall(ctx, memo.RecallRequest{Query: "codegraph architecture", Repo: "demo", Limit: 5})
	if err != nil || len(rec.Hits) == 0 || rec.Hits[0].Path != "codegraph/demo.md" {
		t.Fatalf("Recall = (%+v, %v)", rec, err)
	}
}
