package bank_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/bank"
)

func TestRotateBankHandoffsAndRootNotes(t *testing.T) {
	dir := t.TempDir()
	handoffs := filepath.Join(dir, "handoffs")
	if err := os.MkdirAll(handoffs, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-20 * 24 * time.Hour)
	newTime := now.Add(-2 * 24 * time.Hour)
	oldPath := filepath.Join(handoffs, "2026-11-20-old.md")
	newPath := filepath.Join(handoffs, "2026-12-08-new.md")
	mustWriteFile(t, oldPath, "# old handoff\n", oldTime)
	mustWriteFile(t, newPath, "# new handoff\n", newTime)
	mustWriteFile(t, filepath.Join(dir, "loose-note.md"), "# misplaced\n", now)
	mustWriteFile(t, filepath.Join(dir, "MEMORY.md"), "# index\n", now)

	dry, err := bank.RotateBank(dir, now, bank.RotateOptions{DryRun: true})
	if err != nil || dry.HandoffsRotated != 1 || len(dry.MisplacedRootNotes) != 1 || dry.MisplacedRootNotes[0] != "loose-note.md" {
		t.Fatalf("dry RotateBank = (%+v, %v)", dry, err)
	}
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatal("dry run should not move old handoff")
	}

	rep, err := bank.RotateBank(dir, now, bank.RotateOptions{})
	if err != nil || rep.HandoffsRotated != 1 {
		t.Fatalf("RotateBank = (%+v, %v)", rep, err)
	}
	moved := filepath.Join(dir, "archive", "handoffs", "2026-11-20-old.md")
	info, err := os.Stat(moved)
	if err != nil {
		t.Fatalf("moved handoff missing: %v", err)
	}
	if !info.ModTime().UTC().Equal(oldTime) {
		t.Fatalf("mtime not preserved: got %s want %s", info.ModTime().UTC(), oldTime)
	}
	if _, err := os.Stat(newPath); err != nil {
		t.Fatal("fresh handoff should remain in handoffs/")
	}
}

func TestRotateBankSessionHistoryNewestFirst(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	body := strings.Repeat("detail line\n", 40)
	history := "# Session History\n\n" +
		"## 2026-12-09 — Newest\n" + body + "\n" +
		"## 2026-11-28 — Older Nov\n" + body + "\n" +
		"## 2026-10-15 — Oldest Oct\n" + body
	histPath := filepath.Join(dir, "sessionHistory.md")
	mustWriteFile(t, histPath, history, now)

	rep, err := bank.RotateBank(dir, now, bank.RotateOptions{HistoryMaxBytes: 700})
	if err != nil || rep.HistorySectionsRotated != 2 || len(rep.HistoryArchiveFiles) != 2 {
		t.Fatalf("RotateBank(history) = (%+v, %v)", rep, err)
	}
	keptRaw, _ := os.ReadFile(histPath)
	if !strings.Contains(string(keptRaw), "2026-12-09") || strings.Contains(string(keptRaw), "2026-11-28") {
		t.Fatalf("unexpected kept sessionHistory.md:\n%s", keptRaw)
	}
	novRaw, err := os.ReadFile(filepath.Join(dir, "archive", "sessionHistory-2026-11.md"))
	if err != nil || !strings.Contains(string(novRaw), "2026-11-28") {
		t.Fatalf("missing Nov archive: %v\n%s", err, novRaw)
	}
	octRaw, err := os.ReadFile(filepath.Join(dir, "archive", "sessionHistory-2026-10.md"))
	if err != nil || !strings.Contains(string(octRaw), "2026-10-15") {
		t.Fatalf("missing Oct archive: %v\n%s", err, octRaw)
	}
}

func mustWriteFile(t *testing.T, path, content string, mod time.Time) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
}
