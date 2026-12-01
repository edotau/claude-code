package instruction

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestManifestLoadAndMigrateDryRunAndApply(t *testing.T) {
	root := t.TempDir()
	writeRel(t, root, "CLAUDE.md", "See `rules/harness/old-rule.md` for details.\n")
	writeRel(t, root, "rules/harness/old-rule.md", "---\nwhen: old rule\npaths:\n  - \"internal/**\"\n---\n# Old\n\n## Details\nBody.\n")
	writeRel(t, root, ManifestRelPath, `{
  "version": 1,
  "migrations": [{"from": "rules/harness/old-rule.md", "to": "rules/harness/new-rule.md", "note": "rename"}]
}`)
	preview, err := Migrate(root, true)
	if err != nil || len(preview) != 2 || !preview[0].DryRun {
		t.Fatalf("dry-run = %+v, %v; want 2 dry-run actions", preview, err)
	}
	if _, err := os.Stat(filepath.Join(root, "rules/harness/old-rule.md")); err != nil {
		t.Fatalf("dry-run moved source file unexpectedly")
	}
	applied, err := Migrate(root, false)
	if err != nil || len(applied) != 2 {
		t.Fatalf("applied = %+v, %v; want 2 actions", applied, err)
	}
	if _, err := os.Stat(filepath.Join(root, "rules/harness/new-rule.md")); err != nil {
		t.Fatalf("destination file missing after migrate: %v", err)
	}
	claude, _ := os.ReadFile(filepath.Join(root, "CLAUDE.md"))
	if !strings.Contains(string(claude), "rules/harness/new-rule.md") || strings.Contains(string(claude), "old-rule.md") {
		t.Fatalf("CLAUDE.md not rewritten:\n%s", claude)
	}
}

func writeRel(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}
