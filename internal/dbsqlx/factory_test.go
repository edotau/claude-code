package dbsqlx_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/dbsqlx"
)

func TestFactorySQLiteMemoryAndPgVectorValidation(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	sq, err := dbsqlx.Open(ctx, dbsqlx.BackendConfig{
		Provider:   dbsqlx.ProviderSQLite,
		MemoryDir:  filepath.Join(root, "memory"),
		Connection: filepath.Join(root, "state", "memory.db"),
	})
	if err != nil {
		t.Fatalf("Open(sqlite): %v", err)
	}
	defer func() { _ = sq.Close() }()
	if err := sq.Remember(ctx, "s1", memo.Entry{Title: "Note", Body: "sqlite backend works"}); err != nil {
		t.Fatalf("sqlite Remember: %v", err)
	}
	res, err := sq.Recall(ctx, memo.RecallRequest{Query: "sqlite backend", SessionID: "s1"})
	if err != nil || len(res.Hits) != 1 {
		t.Fatalf("sqlite Recall = (%+v, %v)", res, err)
	}
	if _, err := dbsqlx.Open(ctx, dbsqlx.BackendConfig{Provider: "unknown"}); err == nil {
		t.Fatal("Open(unknown) succeeded, want error")
	}
	if _, err := dbsqlx.ParsePoolConfig(""); err == nil {
		t.Fatal("ParsePoolConfig('') succeeded, want error")
	}
	if pc, err := dbsqlx.ParsePoolConfig("postgres://user:pass@localhost:5432/mem"); err != nil || pc.MaxConns != 25 {
		t.Fatalf("ParsePoolConfig valid = (%+v, %v)", pc, err)
	}
	ddl := dbsqlx.SchemaSQL(768)
	if len(ddl) < 5 || !strings.Contains(ddl[1], "vector(768)") {
		t.Fatalf("SchemaSQL(768) unexpected: %v", ddl)
	}
}

func TestOpenWithSetupOverrideAndHook(t *testing.T) {
	ctx := t.Context()
	overridden := false
	be, err := dbsqlx.Open(ctx, dbsqlx.BackendConfig{
		Provider:   dbsqlx.ProviderSQLite,
		Connection: ":memory:",
		Setup: dbsqlx.SetupHook{
			Override: true,
			Fn: func(ctx context.Context, _ dbsqlx.BackendConfig, b dbsqlx.Backend) error {
				overridden = true
				sq := b.(*dbsqlx.SQLiteBackend)
				_, err := sq.DB().ExecContext(ctx, `CREATE TABLE custom_only (id INTEGER PRIMARY KEY)`)
				return err
			},
		},
	})
	if err != nil || !overridden {
		t.Fatalf("Open(override) = (%v, overridden=%v)", err, overridden)
	}
	defer func() { _ = be.Close() }()
	sq := be.(*dbsqlx.SQLiteBackend)
	var name string
	if err := sq.DB().QueryRowContext(ctx, `SELECT name FROM sqlite_schema WHERE name='memories'`).Scan(&name); err == nil {
		t.Fatalf("default table memories created despite OverridesSchema=true")
	}
	if err := sq.DB().QueryRowContext(ctx, `SELECT name FROM sqlite_schema WHERE name='custom_only'`).Scan(&name); err != nil {
		t.Fatalf("custom_only table missing after override Setup: %v", err)
	}
}
