package plans

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
)

func TestRehomeMovesArchivesOlderCollisionAndRepointsRefs(t *testing.T) {
	cfg := hermetic(t)
	oldDir, newDir := filepath.Join(cfg, "plans", "claude"), filepath.Join(cfg, "plans", "claude-code")
	writeFile(t, filepath.Join(oldDir, "2026-11-29-a.md"), "a\n")
	writeFile(t, filepath.Join(oldDir, "2026-11-29-dup.md"), "old copy\n")
	writeFile(t, filepath.Join(newDir, "2026-11-29-dup.md"), "newer copy\n")
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(oldDir, "2026-11-29-dup.md"), past, past); err != nil {
		t.Fatal(err)
	}
	ref := filepath.Join(cfg, "memory", "note.md")
	writeFile(t, ref, "see ~/.claude/plans/claude/2026-11-29-a.md and plans/claude-code/x.md\n")

	changes, err := Rehome("claude", "claude-code", false)
	if err != nil || len(changes) != 2 {
		t.Fatalf("Rehome = %v, %v", changes, err)
	}
	if got := readFile(t, filepath.Join(newDir, "2026-11-29-a.md")); got != "a\n" {
		t.Errorf("moved plan = %q", got)
	}
	if got := readFile(t, filepath.Join(newDir, "2026-11-29-dup.md")); got != "newer copy\n" {
		t.Errorf("collision kept %q, want the newer copy", got)
	}
	arch := filepath.Join(paths.MemoryStoreDir(), "archive", "plans", "claude-code", "2026-11-29-dup.md")
	if got := readFile(t, arch); got != "old copy\n" {
		t.Errorf("archived = %q, want the older copy", got)
	}
	if got := readFile(t, ref); !strings.Contains(got, "plans/claude-code/2026-11-29-a.md") || strings.Contains(got, "plans/claude/") {
		t.Errorf("reference = %q", got)
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Errorf("emptied folder kept: %v", err)
	}
}

func TestRehomeRejectsPathLikeNames(t *testing.T) {
	hermetic(t)
	if _, err := Rehome("../x", "y", true); err == nil {
		t.Fatal("want an error for a path-like folder")
	}
}
