package plan

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A named record without task boxes moves; a plan with an open box stays; the moved file's links still resolve.
func TestArchiveSingleMovesRecordsAndRebasesLinks(t *testing.T) {
	dir := t.TempDir()
	writePlan(t, dir, "README.md", "| [2026-01-01-record.md](2026-01-01-record.md) | Record |\n")
	writePlan(t, dir, "2026-01-02-open.md", "# Open\n\n- [ ] 1.1 — still to do\n")
	writePlan(t, filepath.Dir(dir), "reference.md", "# Reference\n")
	record := writePlan(t, dir, "2026-01-01-record.md",
		"# Record\n\nSee [the open plan](2026-01-02-open.md) and [a reference](../reference.md).\n")
	if _, moved, err := ArchiveSingle(filepath.Join(dir, "2026-01-02-open.md"), false); err != nil || moved {
		t.Fatalf("a plan with an open task: moved=%v err=%v, want it left in place", moved, err)
	}
	entry, moved, err := ArchiveSingle(record, false)
	if err != nil || !moved || !entry.Archived {
		t.Fatalf("a record without boxes: entry=%+v moved=%v err=%v", entry, moved, err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, ArchiveDirName, "2026-01-01-record.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"(../2026-01-02-open.md)", "(../../reference.md)"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("archived record lacks %s:\n%s", want, raw)
		}
	}
	index, _ := os.ReadFile(filepath.Join(dir, "README.md"))
	if !strings.Contains(string(index), "(archive/2026-01-01-record.md)") {
		t.Errorf("index row not repointed: %s", index)
	}
}

func writePlan(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// The backlog is the active plans with an open box, oldest first; archived and finished plans are not in it.
func TestBacklogListsOpenPlansOldestFirst(t *testing.T) {
	dir := t.TempDir()
	writePlan(t, dir, "2026-01-02-later.md", "# Later\n\n- [ ] 1.1 — second\n- [x] 1.2 — done\n")
	writePlan(t, dir, "2026-01-01-first.md", "# First\n\n```text\n- [ ] in a fence, not a task\n```\n\n- [ ] 2.1 — first\n")
	writePlan(t, dir, "2026-01-03-done.md", "# Done\n\n- [x] 1.1 — done\n")
	writePlan(t, dir, "archive/2025-12-01-old.md", "# Old\n\n- [ ] 9.9 — archived plans are not backlog\n")
	got, err := Backlog(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || filepath.Base(got[0].Path) != "2026-01-01-first.md" || got[0].Open != 1 ||
		filepath.Base(got[1].Path) != "2026-01-02-later.md" || got[1].Open != 1 || got[1].Done != 1 {
		t.Fatalf("Backlog = %+v", got)
	}
}
