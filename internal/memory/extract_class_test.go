package memory

import (
	"testing"
	"time"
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
