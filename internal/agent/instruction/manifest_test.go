package instruction

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestManifestLoadAndMigrateDryRunAndApply(t *testing.T) {
	root := t.TempDir()
	writeRel(t, root, "CLAUDE.md", "See `old-rule.md` and `rules/harness/old-rule.md` for details.\n")
	writeRel(t, root, "old-rule.md", "---\nwhen: old rule\npaths:\n  - \"internal/**\"\n---\n# Old\n\n## Details\nBody.\n")
	writeRel(t, root, ManifestRelPath, `{
  "version": 1,
  "migrations": [{"from": "old-rule.md", "to": "rules/harness/old-rule.md", "note": "rename"}]
}`)
	preview, err := Migrate(root, true)
	if err != nil || len(preview) != 2 || !preview[0].DryRun {
		t.Fatalf("dry-run = %+v, %v; want 2 dry-run actions", preview, err)
	}
	if _, err := os.Stat(filepath.Join(root, "old-rule.md")); err != nil {
		t.Fatalf("dry-run moved source file unexpectedly")
	}
	applied, err := Migrate(root, false)
	if err != nil || len(applied) != 2 {
		t.Fatalf("applied = %+v, %v; want 2 actions", applied, err)
	}
	if _, err := os.Stat(filepath.Join(root, "rules/harness/old-rule.md")); err != nil {
		t.Fatalf("destination file missing after migrate: %v", err)
	}
	want := "See `rules/harness/old-rule.md` and `rules/harness/old-rule.md` for details.\n"
	assertMigrationFile(t, root, "CLAUDE.md", want)
	if again, err := Migrate(root, false); err != nil || len(again) != 0 {
		t.Fatalf("repeat migrate = %+v, %v; want no actions", again, err)
	}
	assertMigrationFile(t, root, "CLAUDE.md", want)
}

func TestMigrateSkipsConflictAndMissing(t *testing.T) {
	for _, conflict := range []bool{true, false} {
		root := t.TempDir()
		files := map[string]string{"CLAUDE.md": "See old.md for details.\n"}
		if conflict {
			files["old.md"], files["new.md"] = "source\n", "destination\n"
		}
		for rel, body := range files {
			writeRel(t, root, rel, body)
		}
		writeRel(t, root, ManifestRelPath, `{"migrations":[{"from":"old.md","to":"new.md"}]}`)
		for _, dryRun := range []bool{true, false} {
			actions, err := Migrate(root, dryRun)
			if err != nil {
				t.Fatalf("conflict=%v dryRun=%v: %v", conflict, dryRun, err)
			}
			var want []MigrationAction
			if conflict {
				want = []MigrationAction{{Kind: "conflict", File: "new.md", From: "old.md", To: "new.md",
					Note: "destination already exists; skipped move and rewrites", DryRun: dryRun}}
			}
			if !slices.Equal(actions, want) {
				t.Fatalf("actions = %+v; want %+v", actions, want)
			}
			for rel, body := range files {
				assertMigrationFile(t, root, rel, body)
			}
		}
	}
}

func assertMigrationFile(t *testing.T, root, rel, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil || string(got) != want {
		t.Fatalf("%s = %q, %v; want %q", rel, got, err, want)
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
