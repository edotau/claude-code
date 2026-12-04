package memo_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/status"
)

func TestEntryNoteAndScopeValidation(t *testing.T) {
	entry := memo.Entry{ID: "e1", DocID: "notes/a.md", Kind: memo.EntryDecision, Body: "use stdlib"}
	if !entry.IsValid() {
		t.Fatal("valid Entry rejected")
	}
	entry.Body = ""
	if entry.IsValid() {
		t.Fatal("Entry with empty Body should be invalid")
	}

	note := memo.Note{
		Path:        "notes/a.md",
		Frontmatter: memo.Frontmatter{Name: "a", Description: "desc", Type: memo.NoteReference, Repo: "r1"},
	}
	if !note.Frontmatter.IsValid() {
		t.Fatal("valid Frontmatter rejected")
	}
	row := note.IndexRow()
	if row.Name != "a" || row.Path != "notes/a.md" || row.Type != memo.NoteReference || row.Repo != "r1" {
		t.Fatalf("IndexRow mismatch: %+v", row)
	}

	global := memo.DocScope{DocID: "notes/a.md", Kind: memo.ScopeGlobal}
	repoMissingVal := memo.DocScope{DocID: "notes/a.md", Kind: memo.ScopeRepo}
	repoWithVal := memo.DocScope{DocID: "notes/a.md", Kind: memo.ScopeRepo, Value: "r1"}
	if !global.IsValid() || repoMissingVal.IsValid() || !repoWithVal.IsValid() {
		t.Fatal("DocScope.IsValid mismatch for global vs repo scopes")
	}
}

func TestLinkRefFormattingAndGraphNodeID(t *testing.T) {
	pkgRef := memo.LinkRef{Kind: memo.LinkPkg, Target: "internal/core/memo"}
	if got := pkgRef.GraphNodeID(); got != "pkg:internal/core/memo" {
		t.Fatalf("pkg GraphNodeID = %q", got)
	}
	if got := pkgRef.String(); got != "pkg:internal/core/memo" {
		t.Fatalf("pkg String = %q", got)
	}

	prefixed := memo.LinkRef{Kind: memo.LinkFile, Target: "file:a/b.go"}
	if prefixed.GraphNodeID() != "file:a/b.go" || prefixed.String() != "file:a/b.go" {
		t.Fatalf("already-prefixed LinkRef double-prefixed: id=%q str=%q", prefixed.GraphNodeID(), prefixed.String())
	}

	explicit := memo.LinkRef{Kind: memo.LinkNote, Target: "ignored", NodeID: graph.NodeID("sym:x.Y")}
	if explicit.GraphNodeID() != "sym:x.Y" {
		t.Fatalf("explicit NodeID should win, got %q", explicit.GraphNodeID())
	}

	noteRef := memo.LinkRef{Kind: memo.LinkNote, Target: "notes/a.md"}
	if noteRef.GraphNodeID() != "" || noteRef.String() != "note:notes/a.md" {
		t.Fatalf("non-code LinkRef = (id=%q str=%q)", noteRef.GraphNodeID(), noteRef.String())
	}
}

func TestBatchAndCandidateValidation(t *testing.T) {
	batch := memo.Batch{
		ID:     "b1",
		Status: status.JobRunning,
		Ops:    []memo.Op{{Kind: memo.OpUpsert}, {Kind: memo.OpReindex}},
	}
	if !batch.IsValid() {
		t.Fatal("valid Batch rejected")
	}
	batch.Ops = append(batch.Ops, memo.Op{Kind: memo.OpKind("bad")})
	if batch.IsValid() {
		t.Fatal("Batch with invalid Op should be invalid")
	}

	cand := memo.Candidate{ID: "c1", Kind: memo.EntryGotcha, Text: "watch out"}
	if !cand.IsValid() || (memo.Candidate{ID: "c1", Kind: memo.EntryGotcha}).IsValid() {
		t.Fatal("Candidate.IsValid mismatch")
	}
}
