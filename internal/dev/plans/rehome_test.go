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

func TestRehomeRefusesNestedDirsAndListsThem(t *testing.T) {
	cfg := hermetic(t)
	writeFile(t, filepath.Join(cfg, "plans", "claude", "2026-11-29-a.md"), "a\n")
	writeFile(t, filepath.Join(cfg, "plans", "claude", "sub", "b.md"), "b\n")
	_, err := Rehome("claude", "claude-code", false)
	if err == nil || !strings.Contains(err.Error(), "sub") {
		t.Fatalf("err = %v, want a refusal naming sub", err)
	}
	if _, serr := os.Stat(filepath.Join(cfg, "plans", "claude", "2026-11-29-a.md")); serr != nil {
		t.Fatalf("nothing may move after a refusal: %v", serr)
	}
}

func TestRehomeResumesAfterARewriteFailure(t *testing.T) {
	cfg := hermetic(t)
	writeFile(t, filepath.Join(cfg, "plans", "claude", "2026-11-29-a.md"), "a\n")
	ref := filepath.Join(cfg, "memory", "note.md")
	writeFile(t, ref, "see plans/claude/2026-11-29-a.md and plans/claude/other.md\n")
	real := writeRef
	writeRef = func(string, []byte, os.FileMode) error { return os.ErrPermission }
	if _, err := Rehome("claude", "claude-code", false); err == nil {
		t.Fatal("want the rewrite failure")
	}
	writeRef = real
	if _, err := os.Stat(filepath.Join(cfg, "plans", "claude", "2026-11-29-a.md")); err != nil {
		t.Fatalf("the plan moved before its references were repointed: %v", err)
	}
	if _, err := Rehome("claude", "claude-code", false); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, ref); !strings.Contains(got, "plans/claude-code/2026-11-29-a.md") || !strings.Contains(got, "plans/claude/other.md") {
		t.Errorf("reference = %q, want only the moved file repointed", got)
	}
	if _, err := os.Stat(filepath.Join(cfg, "plans", "claude")); !os.IsNotExist(err) {
		t.Errorf("source folder kept after a complete rerun: %v", err)
	}
}

func TestRehomeLeavesAnOlderCopyWithAnOpenClaim(t *testing.T) {
	cfg := hermetic(t)
	oldPath := filepath.Join(cfg, "plans", "claude", "2026-11-29-dup.md")
	writeFile(t, oldPath, "- [ ] 1.1 Task owns: a.go <!-- working: lane-x -->\n")
	writeFile(t, filepath.Join(cfg, "plans", "claude-code", "2026-11-29-dup.md"), "newer\n")
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(oldPath, past, past); err != nil {
		t.Fatal(err)
	}
	if _, err := Rehome("claude", "claude-code", false); err == nil || !strings.Contains(err.Error(), "open claimed task") {
		t.Fatalf("err = %v, want the claimed copy left in place", err)
	}
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatalf("claimed plan moved: %v", err)
	}
}

func TestRehomeAtomicWriteFailureLeavesTheReferenceIntact(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	cfg := hermetic(t)
	writeFile(t, filepath.Join(cfg, "plans", "claude", "2026-11-29-a.md"), "a\n")
	dir := filepath.Join(cfg, "memory")
	ref := filepath.Join(dir, "note.md")
	writeFile(t, ref, "see plans/claude/2026-11-29-a.md\n")
	if err := os.Chmod(dir, 0o500); err != nil { // the temp sibling cannot be created
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(dir, 0o755) }()
	if _, err := Rehome("claude", "claude-code", false); err == nil {
		t.Fatal("want the write failure")
	}
	if got := readFile(t, ref); got != "see plans/claude/2026-11-29-a.md\n" {
		t.Errorf("reference = %q, want it untouched", got)
	}
}

func TestRehomeUnreadableReferenceMovesNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	cfg := hermetic(t)
	plan := filepath.Join(cfg, "plans", "claude", "2026-11-29-a.md")
	writeFile(t, plan, "a\n")
	ref := filepath.Join(cfg, "memory", "locked.md")
	writeFile(t, ref, "plans/claude/2026-11-29-a.md\n")
	if err := os.Chmod(ref, 0); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(ref, 0o644) }()
	if _, err := Rehome("claude", "claude-code", false); err == nil {
		t.Fatal("want the read failure")
	}
	if _, err := os.Stat(plan); err != nil {
		t.Fatalf("a plan moved despite the failed reference read: %v", err)
	}
}

func TestRehomeRerunKeepsTheCollisionDecisionAfterARewriteFailure(t *testing.T) {
	cfg := hermetic(t)
	srcPlan := filepath.Join(cfg, "plans", "claude", "2026-11-29-dup.md")
	dstPlan := filepath.Join(cfg, "plans", "claude-code", "2026-11-29-dup.md")
	writeFile(t, srcPlan, "older source, see plans/claude/2026-11-29-dup.md\n")
	writeFile(t, dstPlan, "newer dest\n")
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(srcPlan, past, past); err != nil {
		t.Fatal(err)
	}
	failing := filepath.Join(cfg, "docs", "z.md") // docs is walked after plans, so the source plan is rewritten first
	writeFile(t, failing, "plans/claude/2026-11-29-dup.md\n")
	real := writeRef
	writeRef = func(p string, b []byte, m os.FileMode) error {
		if p == failing {
			return os.ErrPermission
		}
		return real(p, b, m)
	}
	_, err := Rehome("claude", "claude-code", false)
	writeRef = real
	if err == nil {
		t.Fatal("want the rewrite failure")
	}
	if got := mtime(srcPlan); !got.Equal(past) {
		t.Fatalf("source plan mtime = %v, want the original %v kept", got, past)
	}
	if _, err := Rehome("claude", "claude-code", false); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, dstPlan); got != "newer dest\n" {
		t.Errorf("dest = %q, want the newer copy kept", got)
	}
}
