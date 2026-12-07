package bank

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/status"
)

func TestApplyWritesIndexesAppendsAndDeletes(t *testing.T) {
	s := newBank(t)
	report := memo.Report{Question: "why does resize fail", Method: "m", Findings: "f", Evidence: "e", Verdict: "v"}
	note := &memo.Note{
		Path:        "reports/2026-01-02-widget-audit.md",
		Frontmatter: memo.Frontmatter{Name: "widget-audit", Description: "Audit of the widget cache", Type: memo.NoteReport},
		Body:        report.Render(),
		CodeLinks:   []memo.LinkRef{{Kind: memo.LinkFile, Target: "internal/widget/cache.go"}},
	}
	done, err := s.Apply(t.Context(), memo.Batch{Ops: []memo.Op{{Kind: memo.OpUpsert, Note: note}}}, DefaultIndexRows)
	if err != nil || done.Status != status.JobPassed || done.Outcome != status.OutcomeChanged {
		t.Fatalf("Apply(upsert) = %s/%s, %v; want passed and changed", done.Status, done.Outcome, err)
	}
	raw, err := os.ReadFile(filepath.Join(s.Dir(), filepath.FromSlash(note.Path)))
	if err != nil {
		t.Fatal(err)
	}
	if missing := (memo.Report{}).MissingIn(string(raw)); len(missing) != 0 {
		t.Fatalf("a rendered report lacks sections %v:\n%s", missing, raw)
	}
	if n := bankInt(t, s, `SELECT count(*) FROM docs WHERE path=? AND type=?`, note.Path, string(memo.NoteReport)); n != 1 {
		t.Fatalf("docs rows of type report for the note = %d, want 1", n)
	}
	if n := bankInt(t, s, `SELECT count(*) FROM links WHERE target LIKE '%internal/widget/cache.go'`); n == 0 {
		t.Fatal("the note's code link was not indexed")
	}

	entry := &memo.Entry{Path: "decisionLog.md", Title: "Flush first", Body: "The cache is flushed before a resize."}
	if _, err := s.Apply(t.Context(), memo.Batch{Ops: []memo.Op{{Kind: memo.OpAppend, Entry: entry}}}, DefaultIndexRows); err != nil {
		t.Fatalf("Apply(append): %v", err)
	}
	log, err := os.ReadFile(filepath.Join(s.Dir(), "decisionLog.md"))
	if err != nil || !strings.Contains(string(log), "## Flush first") {
		t.Fatalf("decisionLog.md = (%q, %v), want the appended section", log, err)
	}

	same, err := s.Apply(t.Context(), memo.Batch{Ops: []memo.Op{{Kind: memo.OpReindex}}}, DefaultIndexRows)
	if err != nil || same.Outcome != status.OutcomeUnchanged {
		t.Fatalf("Apply(reindex) on a current bank = %s, %v; want unchanged", same.Outcome, err)
	}
	if _, err := s.Apply(t.Context(), memo.Batch{Ops: []memo.Op{{Kind: memo.OpDelete, Path: note.Path}}}, DefaultIndexRows); err != nil {
		t.Fatalf("Apply(delete): %v", err)
	}
	if n := bankInt(t, s, `SELECT count(*) FROM docs WHERE path=?`, note.Path); n != 0 {
		t.Fatalf("docs rows after delete = %d, want 0", n)
	}
}

func TestApplyRefusesPathsOutsideTheBank(t *testing.T) {
	s := newBank(t)
	for _, path := range []string{"../escape.md", "notes/not-markdown.txt", ""} {
		op := memo.Op{Kind: memo.OpUpsert, Path: path, Note: &memo.Note{Path: path, Body: "x"}}
		done, err := s.Apply(t.Context(), memo.Batch{Ops: []memo.Op{op}}, DefaultIndexRows)
		if err == nil || done.Status != status.JobFailed {
			t.Fatalf("Apply(%q) = %s, %v; want a failed batch", path, done.Status, err)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(s.Dir()), "escape.md")); err == nil {
		t.Fatal("a note was written outside the bank")
	}
}
