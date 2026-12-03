package memory

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// archiveFile runs archiveFileLocked under the bank lock for direct disk-archiver tests.
func archiveFile(name string, capLines int, now time.Time) (moved int, err error) {
	err = withBankLock(BankLockWait, func() (e error) { moved, e = archiveFileLocked(name, capLines, now); return })
	return moved, err
}

// seedConventionBlock plants one id-marked conventions.md bullet in the bank and returns its id.
func seedConventionBlock(t *testing.T) string {
	t.Helper()
	id, err := RememberSupersedes("feedback", "promote me to home", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// judgmentFixture seeds a proj bank with one convention block; before is its conventions.md.
func judgmentFixture(t *testing.T) (id, localPath string, before []byte) {
	t.Helper()
	tempConfig(t)
	ensureBank(t)
	id = seedConventionBlock(t)
	localPath = Path("conventions.md")
	before, _ = os.ReadFile(localPath)
	return id, localPath, before
}

// TestPromoteJudgmentTargetsPrintOnly: rules/skill only print the block and procedure.
func TestPromoteJudgmentTargetsPrintOnly(t *testing.T) {
	ref := assets.MemoryPromoteProcedure()
	id, localPath, before := judgmentFixture(t)
	homePath := filepath.Join(paths.MemoryStoreDir(), "conventions.md")
	_, homeErrBefore := os.Stat(homePath)
	for _, to := range []string{"rules", "skill"} {
		out, err := Promote(id, to)
		if err != nil {
			t.Fatalf("Promote --to %s: %v", to, err)
		}
		if !strings.Contains(out, "target: ") {
			t.Errorf("--to %s output missing the target line: %q", to, out)
		}
		if !strings.Contains(out, ref) {
			t.Errorf("--to %s output missing the embedded promote procedure:\n%s", to, out)
		}
		after, err := os.ReadFile(localPath)
		if err != nil || string(before) != string(after) {
			t.Errorf("--to %s rewrote the local bank: before=%q after=%q err=%v", to, before, after, err)
		}
		if _, err := os.Stat(homePath); homeErrBefore != nil && err == nil {
			t.Errorf("--to %s wrote the home bank file that didn't exist before", to)
		}
	}
}

// TestPromoteClaudeMDNeedsADreamRun: claude-md is refused outside a dream run and printed inside one.
func TestPromoteClaudeMDNeedsADreamRun(t *testing.T) {
	id, localPath, before := judgmentFixture(t)
	t.Run("RefusedOutsideDream", func(t *testing.T) {
		t.Setenv(dreamChildEnv, "")
		_, err := Promote(id, "claude-md")
		if err == nil {
			t.Fatal("Promote --to claude-md outside a dream run = nil error, want one")
		}
		if !strings.Contains(err.Error(), "memory update --dream") || !strings.Contains(err.Error(), "--to rules") {
			t.Errorf("error missing the reason/alternative: %v", err)
		}
		after, rerr := os.ReadFile(localPath)
		if rerr != nil || string(before) != string(after) {
			t.Errorf("--to claude-md rewrote the local bank: before=%q after=%q err=%v", before, after, rerr)
		}
	})
	t.Run("AllowedInsideDream", func(t *testing.T) {
		t.Setenv(dreamChildEnv, "1")
		out, err := Promote(id, "claude-md")
		if err != nil {
			t.Fatalf("Promote --to claude-md inside a dream run: %v", err)
		}
		if !strings.Contains(out, "target: ") {
			t.Errorf("--to claude-md output missing the target line: %q", out)
		}
	})
}

func TestPrunePreservesEntryBytes(t *testing.T) {
	for _, name := range []string{"conventions.md", "decisionLog.md", "progress.md"} {
		t.Run(name, func(t *testing.T) {
			tempConfig(t)
			head := "# Bank\n\n\n"
			old, kept := "- old <!-- id:12345678 -->\n\n\n", "- newest <!-- id:23456789 -->"
			if name == "decisionLog.md" {
				old, kept = "## 2026-01-01 — old <!-- id:12345678 -->\n\n\n", "## 2026-11-26 — newest <!-- id:23456789 -->"
			}
			body := head + old + kept
			want := head + kept
			if name == "progress.md" {
				head += "## What Works\n\n\n"
				kept += "\n\n\n"
				body, want = head+kept+old, head+kept[:len(kept)-1] // the newline joining the moved entry goes with it
			}
			write(t, Path(name), body)
			if n, err := archiveFile(name, 1, testEnv().now); err != nil || n != 1 {
				t.Fatalf("archive = %d, %v", n, err)
			}
			if got := mustRead(t, Path(name)); got != want {
				t.Errorf("kept bytes changed: got %q want %q", got, want)
			}
			if sectionFiles[name] { // session state past its cap is dropped, never archived
				if _, err := os.Stat(archivePath(name, testEnv().now)); !os.IsNotExist(err) {
					t.Errorf("section file overflow was archived: stat err %v", err)
				}
				return
			}
			if got := mustRead(t, archivePath(name, testEnv().now)); !strings.Contains(got, old) {
				t.Errorf("moved bytes changed: %q", got)
			}
		})
	}
}

// A rotation or prune leaves exactly what the store renders once the moved rows leave the doc (section headings stay).
func TestPartitionDocMatchesStoreRender(t *testing.T) {
	var hist strings.Builder
	hist.WriteString("# Session History\n\n> Newest first.\n\n")
	for i := sessionHistoryMaxEntries; i >= 0; i-- {
		fmt.Fprintf(&hist, "## 2026-11-%02d — s%d <!-- id:%08x -->\n\nbody\n\n", i%28+1, i, i+1)
	}
	cases := map[string]string{
		"sessionHistory.md": strings.TrimSuffix(hist.String(), "\n"),
		"conventions.md":    "# C\n\n- old <!-- id:12345678 -->\n- newest <!-- id:23456789 -->\n",
		"progress.md":       "# P\n\n## What Works\n\n- newest <!-- id:23456789 -->\n- old <!-- id:12345678 -->\n",
	}
	for name, body := range cases {
		d := ParseDoc(name, []byte(body))
		_, keep, _ := docOverflow(d, 1)
		if name == "sessionHistory.md" {
			_, keep, _ = sessionOverflow(body)
		}
		text, moved := partitionDoc(d, keep)
		rows := d
		rows.Entries = slices.DeleteFunc(slices.Clone(d.Entries), func(e DocEntry) bool {
			return e.ID != "" && slices.ContainsFunc(moved, func(m string) bool { return strings.Contains(m, strings.TrimRight(e.block(), "\n")) })
		})
		if len(moved) == 0 || len(rows.Entries) == 0 || text != string(rows.Render()) || !rowsRoundTrip(ParseDoc(name, []byte(text))) {
			t.Errorf("%s: retained %q, store renders %q", name, text, rows.Render())
		}
	}
}

func TestPruneKeepsOutsideArchiveEdit(t *testing.T) {
	tempConfig(t)
	path := Path("conventions.md")
	body := "# C\n\n- old <!-- id:12345678 -->\n\n- newest <!-- id:23456789 -->\n"
	write(t, path, body)
	archive := archivePath("conventions.md", testEnv().now)
	write(t, archive, "# Archive\n")
	outside := "# Archive\n\n- outside\n"
	prev := readFile
	t.Cleanup(func() { readFile = prev })
	readFile = func(p string) ([]byte, error) {
		b, err := os.ReadFile(p)
		if p == archive && err == nil {
			outside += "more\n"
			write(t, archive, outside)
		}
		return b, err
	}
	if _, err := archiveFile("conventions.md", 1, testEnv().now); err == nil {
		t.Fatal("archive conflict reported as success")
	}
	if got := mustRead(t, archive); got != outside {
		t.Errorf("outside archive edit lost: %q", got)
	}
	if got := mustRead(t, path); got != body {
		t.Errorf("source pruned after archive conflict: %q", got)
	}
}

// Contention must stop archiveFile before any read/rewrite, not merely lock its final write.
func TestPersistenceArchiveFileHonorsRememberLock(t *testing.T) {
	tempConfig(t)
	shortBankWait(t)
	path := Path("conventions.md")
	body := "# Conventions\n\n- old one\n- old two\n"
	write(t, path, body)
	now := time.Now()
	err := WithBankLock(BankLockWait, func() error {
		_, err := archiveFile("conventions.md", 3, now)
		if !errors.Is(err, ErrBankBusy) {
			t.Errorf("archiveFile under Remember's bank lock = %v, want ErrBankBusy", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := aliasRead(t, path); got != body {
		t.Fatal("archiveFile rewrote the bank while its lock was held")
	}
	id, err := RememberSupersedes("feedback", "concurrent knowledge", "", now)
	if err != nil {
		t.Fatal(err)
	}
	n, err := archiveFile("conventions.md", 3, now)
	if err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("fixture did not exercise the archive rewrite")
	}
	combined := aliasRead(t, path) + aliasRead(t, archivePath("conventions.md", now))
	if !strings.Contains(combined, "id:"+id) {
		t.Error("Remember's entry was lost during archiving")
	}
}

func TestSectionSplitKeepsEverySection(t *testing.T) {
	var b strings.Builder
	b.WriteString("# Active\n\n")
	for _, h := range []string{"Focus", "Next", "Blockers", "Focus"} {
		b.WriteString("## " + h + "\n\n")
		for i := range 8 {
			fmt.Fprintf(&b, "- %s bullet %d\n", h, i)
		}
		b.WriteString("\n")
	}
	header, keep, overflow := overflowSplit("activeContext.md", b.String(), 20)
	if got := logicalLineCount(rejoin(header, keep)); got > 20 {
		t.Fatalf("kept %d lines, want <= 20", got)
	}
	heads := strings.Join(keep, "\n")
	for _, h := range []string{"## Focus", "## Next", "## Blockers"} {
		if strings.Count(heads, h+"\n") != 1 {
			t.Fatalf("heading %q not kept exactly once:\n%s", h, heads)
		}
	}
	all := rejoin(header, keep) + strings.Join(overflow, "\n")
	if got := strings.Count(all, "- Focus bullet "); got != 16 {
		t.Fatalf("merged section lost bullets: got %d of 16: %s", got, all)
	}
	if strings.Contains(strings.Join(overflow, "\n"), "## Focus\n") {
		t.Fatalf("repeat was archived as a separate section: %q", overflow)
	}
}

func TestSplitOverflowSurfacesReadErrorNotAbsence(t *testing.T) {
	isolatedConfig(t)
	if err := os.MkdirAll(Path("decisionLog.md"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := archiveFile("decisionLog.md", 5, time.Now()); err == nil {
		t.Error("archiveFile on an unreadable file returned nil, want the read error")
	}
}

func TestExtractBlockSurfacesReadError(t *testing.T) {
	isolatedConfig(t)
	if err := os.MkdirAll(Path("decisionLog.md"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := findBlock("abcd1234")
	if err == nil || errors.Is(err, errNoBlock) {
		t.Errorf("findBlock err = %v, want the read error, not errNoBlock", err)
	}
}
