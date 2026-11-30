package memory

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/textutil"
)

func TestExtractClassOfTable(t *testing.T) {
	const day = 24 * time.Hour
	row := func(path, folder string, a extractAction, why extractReason, age time.Duration) extractRow {
		return extractRow{Path: path, Folder: folder, Action: a, Reason: why, Age: age}
	}
	for _, c := range []struct {
		name string
		r    extractRow
		want extractClass
	}{
		{"empty reason", row("notes/a.md", "notes", extractPurge, extractEmpty, 0), classEmpty},
		{"duplicate reason", row("notes/a.md", "notes", extractPurge, extractDuplicate, 0), classDuplicate},
		{"missing branch reason", row("worktrees/a.md", "worktrees", extractPurge, extractMissingBranch, 0), classWorktreeGone},
		{"result in git reason", row("reports/a.md", "reports", extractPurge, extractResultInGit, 0), classReportInGit},
		{"unmapped purge reason", row("notes/a.md", "notes", extractPurge, extractReason("zzz"), 0), classPurgeOther},
		{"purge ignores age and folder", row("handoffs/a.md", "handoffs", extractPurge, extractEmpty, 99*day), classEmpty},
		{"report 14d-1ns", row("reports/audit.md", "reports", extractRewrite, "", 14*day-1), ""},
		{"report 14d weekly", row("reports/audit.md", "reports", extractRewrite, "", 14*day), classReportWeekly},
		{"leaf implementation- 14d", row("reports/implementation-x.md", "reports", extractRewrite, "", 14*day), classLeafReport},
		{"leaf auto-dispatch- 20d", row("reports/auto-dispatch-x.md", "reports", extractRewrite, "", 20*day), classLeafReport},
		{"leaf bench-results dir", row("reports/q-bench-results/r.md", "reports", extractRewrite, "", 15*day), classLeafReport},
		{"leaf evidence dir", row("reports/.evidence/r.md", "reports", extractRewrite, "", 15*day), classLeafReport},
		{"leaf prefix only on base name", row("reports/wave-dir/audit.md", "reports", extractRewrite, "", 15*day), classReportWeekly},
		{"leaf young", row("reports/wave-1.md", "reports", extractRewrite, "", 13*day), ""},
		{"handoff 7d", row("handoffs/h.md", "handoffs", extractRewrite, "", 7*day), classHandoffWeek},
		{"handoff 7d-1ns", row("handoffs/h.md", "handoffs", extractRewrite, "", 7*day-1), ""},
		{"rewrite other folder", row("notes/n.md", "notes", extractRewrite, "", 90*day), ""},
		{"keep never classed", row("reports/wave-1.md", "reports", extractKeep, "", 90*day), ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := extractClassOf(c.r); got != c.want {
				t.Fatalf("extractClassOf = %q, want %q", got, c.want)
			}
		})
	}
}

func TestExtractClassTotalsGroupsAndSorts(t *testing.T) {
	const unclassedSize = 100 // a row with no class must be left out of every total, bytes included
	rows := []extractRow{
		{Path: "z.md", Size: 5, Class: classHandoffWeek},
		{Path: "skip.md", Size: unclassedSize},
		{Path: "b.md", Size: 3, Class: classEmpty},
		{Path: "a.md", Size: 4, Class: classEmpty},
	}
	got := extractClassTotals(rows)
	if len(got) != 2 || got[0].Class != classEmpty || got[1].Class != classHandoffWeek {
		t.Fatalf("classes = %+v, want empty_file then handoff_over_7_days", got)
	}
	wantTotal(t, got[0], "purge", 2, 7, "[b.md a.md]")
	wantTotal(t, got[1], "rewrite", 1, 5, "[z.md]")
	if extractClassTotals(nil) != nil {
		t.Fatal("no rows must give no totals")
	}
}

func wantTotal(t *testing.T, got extractClassTotal, effect string, files int, bytes int64, paths string) {
	t.Helper()
	if got.Effect != effect || int(got.Files) != files || got.Bytes != bytes || fmt.Sprint(got.Paths) != paths || !got.Proposed {
		t.Fatalf("total = %+v, want effect=%s files=%d bytes=%d paths=%s proposed", got, effect, files, bytes, paths)
	}
}

func TestValidateExtractRunByClassPurge(t *testing.T) {
	for _, c := range []struct {
		name    string
		o       ExtractRunOptions
		wantErr string
	}{
		{"by-class with purge", ExtractRunOptions{ByClass: true, Purge: true}, "--by-class is a dry run: drop --purge"},
		{"by-class with purge and dry-run", ExtractRunOptions{ByClass: true, Purge: true, DryRun: true}, "--by-class is a dry run: drop --purge"},
		{"by-class alone", ExtractRunOptions{ByClass: true, DryRun: true}, ""},
		{"purge alone", ExtractRunOptions{Purge: true}, ""},
		{"bad format", ExtractRunOptions{Format: "xml"}, "--format must be text or json"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := validateExtractRun(c.o)
			switch {
			case c.wantErr == "" && err != nil:
				t.Fatalf("unexpected error %v", err)
			case c.wantErr != "" && (err == nil || err.Error() != c.wantErr):
				t.Fatalf("error = %v, want %q", err, c.wantErr)
			}
		})
	}
}

// stampedExportDB is a fakeExportDB that also keeps per-file stat stamps, like the shadow adapter.
type stampedExportDB struct {
	*fakeExportDB
	stamps map[string]string
}

func (s *stampedExportDB) Stamp(rel string) (string, error) { return s.stamps[rel], nil }

func stampOf(t *testing.T, p string) string {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%d:%d", fi.Size(), fi.ModTime().UnixNano())
}

func wantDiskChanged(t *testing.T, db ExportDB, root string, want bool, why string) {
	t.Helper()
	if changed, err := diskChanged(db, root); err != nil || changed != want {
		t.Fatalf("%s: changed=%v err=%v, want changed=%v", why, changed, err, want)
	}
}

func TestDiskChangedStatStampShortcut(t *testing.T) {
	root := t.TempDir()
	const rel = "notes/a.md"
	p := filepath.Join(root, "notes", "a.md")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := &fakeExportDB{root: root, docs: map[string]string{rel: "one"}, last: map[string]string{}}
	db := &stampedExportDB{fakeExportDB: base, stamps: map[string]string{}}

	// Rendered sum deliberately wrong: only a re-hash could notice, so "unchanged" proves the file was skipped.
	base.last[rel], db.stamps[rel] = "not-the-real-sum", stampOf(t, p)
	wantDiskChanged(t, db, root, false, "stat-matching file is skipped")
	wantDiskChanged(t, base, root, true, "no stamper falls back to hashing")

	base.last[rel], db.stamps[rel] = textutil.SHA256Hex([]byte("one")), "0:0"
	wantDiskChanged(t, db, root, false, "stale stamp, same bytes")

	if err := os.WriteFile(p, []byte("one-edited"), 0o600); err != nil {
		t.Fatal(err)
	}
	db.stamps[rel] = "3:" + strconv.FormatInt(time.Now().UnixNano(), 10)
	wantDiskChanged(t, db, root, true, "edited file")

	base.last[rel], db.stamps[rel] = "", stampOf(t, p)
	wantDiskChanged(t, db, root, true, "never rendered is never skipped")
}
