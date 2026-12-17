package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/ops/doctor"
	"github.com/edotau/claude-code/internal/store/sqlite"
	"github.com/edotau/claude-code/internal/tools/ctxstore"
)

func TestContextHealthUpgradeNeverSuggestsPurgingData(t *testing.T) {
	t.Setenv("CONTEXT_MODE_DB_PATH", "")
	state := t.TempDir()
	path := ctxstore.DefaultDBPath(state)
	st, err := ctxstore.Open(t.Context(), ctxstore.Options{StateDir: state, Workdir: filepath.Join(state, "repo")})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`UPDATE meta SET value = '1' WHERE key = 'schema_version'`); err != nil {
		t.Fatal(err)
	}
	findings := checkCtxStore(t.Context(), state)
	if len(findings) != 1 || findings[0].Status != doctor.StatusWarn || findings[0].FixCommand != "claude-code ctx stats" {
		t.Fatalf("upgrade finding: %+v", findings)
	}
	if strings.Contains(findings[0].FixCommand, "purge") {
		t.Fatal("schema upgrade suggested destructive cleanup")
	}
	var version string
	if err := db.QueryRow(`SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&version); err != nil || version != "1" {
		t.Fatalf("doctor mutated schema: %q %v", version, err)
	}
}
