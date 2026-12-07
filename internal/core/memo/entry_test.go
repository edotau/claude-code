package memo_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/memo"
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
