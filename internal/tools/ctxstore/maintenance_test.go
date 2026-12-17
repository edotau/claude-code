package ctxstore

import (
	"path/filepath"
	"strconv"
	"testing"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/store/sqlite"
)

func TestSizeCeilingPreservesSourcesWhenFreePagesExceedBudget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "context.db")
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE padding(value BLOB); INSERT INTO padding VALUES(zeroblob(4194304)); DROP TABLE padding`)
	if closeErr := db.Close(); err != nil || closeErr != nil {
		t.Fatalf("padding fixture: %v %v", err, closeErr)
	}
	s := referenceStore(t, path, t.TempDir())
	_, err = s.Index(t.Context(), memo.CtxIndexRequest{Path: "exec:retained", Kind: "execution", Content: "keep this context"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	if s.dbSizeBytes() <= 1<<20 {
		t.Fatal("fixture did not retain allocated free pages")
	}
	if err := s.enforceSizeCeiling(t.Context(), 1<<20); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sources WHERE path = 'exec:retained'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("free pages evicted live source: count=%d err=%v", count, err)
	}
}

func TestSchemaOpenNeverDowngradesFutureVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "context.db")
	s := referenceStore(t, path, t.TempDir())
	future := strconv.Itoa(DatabaseSchemaVersion + 1)
	if _, err := s.db.Exec(`UPDATE meta SET value = ? WHERE key = 'schema_version'`, future); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	other, err := Open(t.Context(), Options{DBPath: path})
	if err == nil {
		_ = other.Close()
		t.Fatal("future schema accepted by older implementation")
	}
	db, err := sqlite.OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var version string
	if err := db.QueryRow(`SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&version); err != nil || version != future {
		t.Fatalf("future schema changed: %q %v", version, err)
	}
}

func TestSizeCeilingStillEvictsWhenLivePagesExceedBudget(t *testing.T) {
	s := referenceStore(t, filepath.Join(t.TempDir(), "context.db"), t.TempDir())
	_, err := s.Index(t.Context(), memo.CtxIndexRequest{Path: "exec:old", Kind: "execution", Content: "evict this context"})
	if err != nil {
		t.Fatal(err)
	}
	used, err := s.liveDatabaseBytes(t.Context())
	if err != nil || used <= 1 {
		t.Fatalf("live bytes=%d err=%v", used, err)
	}
	if err := s.enforceSizeCeiling(t.Context(), used-1); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sources`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("live pressure did not evict: count=%d err=%v", count, err)
	}
}
