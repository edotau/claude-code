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
