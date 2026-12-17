package codegraph

import (
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/store/sqlite"
)

func TestChangeTimeColumnMigratesExistingGraph(t *testing.T) {
	db, err := sqlite.OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	old := strings.Replace(graphSchema, "  ctime_ns  INTEGER NOT NULL DEFAULT 0,\n", "", 1)
	if err := sqlite.Reconcile(t.Context(), db, sqlite.Schema{Name: "codegraph", DDL: old}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO nodes(id, key, kind, name) VALUES(1, 'file:a.go', 'file', 'a.go')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO files(node, size, mtime_ns, hash, lines, state)
		VALUES(1, 10, 123, 'original-hash', 2, 'extracted')`); err != nil {
		t.Fatal(err)
	}
	idx := &Index{db: db, root: t.TempDir()}
	if err := idx.prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	var hash string
	var ctime int64
	if err := db.QueryRowContext(t.Context(), "SELECT hash, ctime_ns FROM files WHERE node = 1").Scan(&hash, &ctime); err != nil {
		t.Fatal(err)
	}
	if hash != "original-hash" || ctime != 0 {
		t.Fatalf("migrated hash=%q ctime=%d", hash, ctime)
	}
}
