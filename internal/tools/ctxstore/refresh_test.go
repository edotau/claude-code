package ctxstore

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/core/memo"
)

func TestDeletedDirectoryInvalidation(t *testing.T) {
	root := t.TempDir()
	s := referenceStore(t, filepath.Join(t.TempDir(), "context.db"), root)
	dir := filepath.Join(root, "sub")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	writeContextFile(t, filepath.Join(dir, "data.txt"), "needle deleted\n")
	writeContextFile(t, filepath.Join(root, "submarine.txt"), "needle retained\n")
	req := memo.CtxSearchRequest{Queries: []string{"needle"}, Paths: []string{"."}}
	if got := searchReference(t, s, req, false); len(got.Hits) != 2 {
		t.Fatalf("initial: %+v", got)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	req.Paths = []string{"sub/"}
	if got := searchReference(t, s, req, false); len(got.Hits) != 0 {
		t.Fatalf("deleted directory returned stale or adjacent sources: %+v", got)
	}
	req.Paths = nil
	if got := searchReference(t, s, req, false); len(got.Hits) != 1 || got.Hits[0].Path != "submarine.txt" {
		t.Fatalf("stored snapshot retained deleted descendants: %+v", got)
	}
}
