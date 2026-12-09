package sqlite_test

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/store/sqlite"
)

func TestWithTxRollsBackOnError(t *testing.T) {
	db := openReconciled(t, filepath.Join(t.TempDir(), "app.db"), notesBaseDDL)
	boom := errors.New("boom")

	err := sqlite.WithTx(t.Context(), db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), "INSERT INTO notes (body) VALUES ('doomed')"); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("WithTx = %v; want the callback error", err)
	}
	if n := countNotes(t, db); n != 0 {
		t.Fatalf("notes = %d after rollback; want 0", n)
	}
}
