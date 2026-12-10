package sqlite_test

import (
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/store/sqlite"
)

func BenchmarkMatchesReadOnly(b *testing.B) {
	ctx := b.Context()
	path := filepath.Join(b.TempDir(), "state", "docs", "docs.db")
	rw, err := sqlite.Open(path)
	if err != nil {
		b.Fatal(err)
	}
	schema := sqlite.Schema{Name: "docs", DDL: ftsBaseDDL, DBPath: path}
	if err := sqlite.Reconcile(ctx, rw, schema); err != nil {
		_ = rw.Close()
		b.Fatal(err)
	}
	_ = rw.Close()

	ro, err := sqlite.OpenReadOnlyContext(ctx, path)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = ro.Close() })

	b.ReportAllocs()
	for b.Loop() {
		if !sqlite.Matches(ctx, ro, schema) {
			b.Fatal("Matches = false, want true")
		}
	}
}
